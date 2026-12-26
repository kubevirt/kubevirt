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
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"time"

	routev1 "github.com/openshift/api/route/v1"
	jsonpatch "gopkg.in/evanphx/json-patch.v4"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/testing"
	"k8s.io/client-go/util/workqueue"

	"go.uber.org/mock/gomock"
	"k8s.io/client-go/tools/cache"

	"kubevirt.io/client-go/kubecli"

	"kubevirt.io/kubevirt/pkg/certificates/triple"
	"kubevirt.io/kubevirt/pkg/certificates/triple/cert"
	"kubevirt.io/kubevirt/pkg/controller"
	"kubevirt.io/kubevirt/pkg/virt-config/featuregate"
	fakestrategy "kubevirt.io/kubevirt/pkg/virt-operator/resource/apply/fake"
	"kubevirt.io/kubevirt/pkg/virt-operator/resource/generate/components"
	"kubevirt.io/kubevirt/pkg/virt-operator/resource/generate/install"
	"kubevirt.io/kubevirt/pkg/virt-operator/util"

	networkv1 "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/apis/k8s.cni.cncf.io/v1"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/tools/record"
	apiregv1 "k8s.io/kube-aggregator/pkg/apis/apiregistration/v1"

	v1 "kubevirt.io/api/core/v1"
)

const (
	kubevirtNamespace                = "kubevirt"
	synchronizationControllerPodName = "synchronization-controller"
	networkAnnotationValue           = "lm-network@migration0"
	networkStatusAnnotationValue     = `
      [{
          "name": "ovn-kubernetes",
          "interface": "eth0",
          "ips": [
              "3.3.3.3",
              "fd02:0:0:3::1844"
          ],
          "mac": "0a:58:0a:82:00:78",
          "default": true,
          "dns": {}
      },{
          "name": "kubevirt/lm-network",
          "interface": "migration0",
          "ips": [
              "2.2.2.2"
          ],
          "mac": "a2:d1:5f:3a:d9:ea",
          "dns": {}
      }]
	`
)

// certificateStrategy limits reconciliation to the certificate and webhook resources.
type certificateStrategy struct {
	fakestrategy.FakeStrategy
	configMaps []*corev1.ConfigMap
	webhook    *admissionregistrationv1.ValidatingWebhookConfiguration
}

func (s *certificateStrategy) ConfigMaps() []*corev1.ConfigMap { return s.configMaps }
func (s *certificateStrategy) ValidatingWebhookConfigurations() []*admissionregistrationv1.ValidatingWebhookConfiguration {
	return []*admissionregistrationv1.ValidatingWebhookConfiguration{s.webhook}
}

var _ = Describe("Apply", func() {

	Context("Services", func() {
		DescribeTable("should account for server-assigned Service networking without hiding managed drift",
			func(changeDesired, changeCached func(*corev1.Service), expectPatch bool) {
				desired := components.NewApiServerService(Namespace)
				cached := desired.DeepCopy()
				cached.Spec.ClusterIP = "10.0.0.1"
				cached.Spec.ClusterIPs = []string{"10.0.0.1"}
				cached.Spec.IPFamilies = []corev1.IPFamily{corev1.IPv4Protocol}
				cached.Spec.IPFamilyPolicy = new(corev1.IPFamilyPolicySingleStack)
				cached.Spec.InternalTrafficPolicy = new(corev1.ServiceInternalTrafficPolicyCluster)
				cached.Spec.SessionAffinity = corev1.ServiceAffinityNone
				if changeDesired != nil {
					changeDesired(desired)
				}
				if changeCached != nil {
					changeCached(cached)
				}
				expectedSpec := desired.Spec.DeepCopy()
				expectedSpec.ClusterIP = cached.Spec.ClusterIP
				expectedSpec.Type = cached.Spec.Type
				expectedSpec.SessionAffinity = corev1.ServiceAffinityNone
				originalCached := cached.DeepCopy()
				payload, err := generateServicePatch(cached, desired)
				Expect(err).NotTo(HaveOccurred())
				Expect(cached).To(Equal(originalCached), "comparison must not mutate the informer cache")
				if expectPatch {
					ops, err := jsonpatch.DecodePatch(payload)
					Expect(err).NotTo(HaveOccurred())
					original, err := json.Marshal(originalCached)
					Expect(err).NotTo(HaveOccurred())
					patched, err := ops.Apply(original)
					Expect(err).NotTo(HaveOccurred())
					actual := &corev1.Service{}
					Expect(json.Unmarshal(patched, actual)).To(Succeed())
					Expect(actual.Spec).To(Equal(*expectedSpec))
					Expect(string(payload)).NotTo(ContainSubstring("\"clusterIPs\""), "leave allocation fields out of the patch when unspecified")
				} else {
					Expect(payload).To(BeEmpty())
				}
			},
			Entry("unchanged allocated fields", nil, nil, false),
			Entry("headless Service", nil, func(s *corev1.Service) {
				s.Spec.ClusterIP = corev1.ClusterIPNone
				s.Spec.ClusterIPs = []string{corev1.ClusterIPNone}
			}, false),
			Entry("selector drift", nil, func(s *corev1.Service) { s.Spec.Selector = map[string]string{"drift": "injected"} }, true),
			Entry("internal traffic policy drift", nil, func(s *corev1.Service) {
				s.Spec.InternalTrafficPolicy = new(corev1.ServiceInternalTrafficPolicyLocal)
			}, true),
			Entry("explicit internal traffic policy", func(s *corev1.Service) {
				s.Spec.InternalTrafficPolicy = new(corev1.ServiceInternalTrafficPolicyLocal)
			}, nil, true),
			Entry("explicit IP family policy", func(s *corev1.Service) {
				s.Spec.IPFamilyPolicy = new(corev1.IPFamilyPolicyRequireDualStack)
			}, nil, true),
			Entry("explicit IP families", func(s *corev1.Service) { s.Spec.IPFamilies = []corev1.IPFamily{corev1.IPv6Protocol} }, nil, true),
			Entry("matching explicit IP family policy", func(s *corev1.Service) {
				s.Spec.IPFamilyPolicy = new(corev1.IPFamilyPolicySingleStack)
			}, nil, false),
		)

		It("should not patch if ClusterIp is empty during update", func() {
			cachedService := &corev1.Service{}
			cachedService.Spec.Type = corev1.ServiceTypeClusterIP
			cachedService.Spec.ClusterIP = "10.10.10.10"

			service := &corev1.Service{}
			service.Spec.Type = corev1.ServiceTypeClusterIP
			service.Spec.ClusterIP = ""

			Expect(generateServicePatch(cachedService, service)).To(BeEmpty())
		})

		It("should replace if ClusterIp is not empty during update and ip changes", func() {
			cachedService := &corev1.Service{}
			cachedService.Spec.Type = corev1.ServiceTypeClusterIP
			cachedService.Spec.ClusterIP = "10.10.10.10"

			service := &corev1.Service{}
			service.Spec.Type = corev1.ServiceTypeClusterIP
			service.Spec.ClusterIP = "10.10.10.11"

			deleteAndReplace := hasImmutableFieldChanged(service, cachedService)
			Expect(deleteAndReplace).To(BeTrue())
		})

		It("should replace if not a ClusterIP service", func() {
			cachedService := &corev1.Service{}
			cachedService.Spec.Type = corev1.ServiceTypeNodePort

			service := &corev1.Service{}
			service.Spec.Type = corev1.ServiceTypeNodePort

			deleteAndReplace := hasImmutableFieldChanged(service, cachedService)
			Expect(deleteAndReplace).To(BeTrue())
		})
	})

	Context("should reconcile configmap", func() {

		var clientset *kubecli.MockKubevirtClient
		var ctrl *gomock.Controller
		var coreclientset *fake.Clientset
		var expectations *util.Expectations
		var kv *v1.KubeVirt
		var stores util.Stores

		operatorNamespace := "opNamespace"
		queue := workqueue.NewTypedRateLimitingQueue[string](workqueue.DefaultTypedControllerRateLimiter[string]())
		duration := &metav1.Duration{
			Duration: time.Hour,
		}

		createCrt := func() *tls.Certificate {
			caKeyPair, _ := triple.NewCA("kubevirt.io", time.Hour)

			encodedCert := cert.EncodeCertPEM(caKeyPair.Cert)
			encodedKey := cert.EncodePrivateKeyPEM(caKeyPair.Key)

			crt, err := tls.X509KeyPair(encodedCert, encodedKey)
			Expect(err).ToNot(HaveOccurred())
			leaf, err := cert.ParseCertsPEM(encodedCert)
			Expect(err).ToNot(HaveOccurred())
			crt.Leaf = leaf[0]

			return &crt
		}

		BeforeEach(func() {
			ctrl = gomock.NewController(GinkgoT())
			kvInterface := kubecli.NewMockKubeVirtInterface(ctrl)
			coreclientset = fake.NewSimpleClientset()

			coreclientset.Fake.PrependReactor("*", "*", func(action testing.Action) (handled bool, obj runtime.Object, err error) {
				Expect(action).To(BeNil())
				return true, nil, nil
			})

			stores = util.Stores{}
			stores.ConfigMapCache = cache.NewStore(cache.DeletionHandlingMetaNamespaceKeyFunc)
			stores.InstallStrategyConfigMapCache = cache.NewStore(cache.MetaNamespaceKeyFunc)

			expectations = &util.Expectations{
				ConfigMap: controller.NewUIDTrackingControllerExpectations(controller.NewControllerExpectationsWithName("ConfigMap")),
			}

			clientset = kubecli.NewMockKubevirtClient(ctrl)
			clientset.EXPECT().KubeVirt(Namespace).Return(kvInterface).AnyTimes()

			kv = &v1.KubeVirt{
				Name:      "kubevirt",
				Namespace: operatorNamespace,
			}
		})

		It("should not patch ConfigMap on sync", func() {
			requiredCMs := components.NewCAConfigMaps(operatorNamespace)
			var requiredCM *corev1.ConfigMap
			for _, cm := range requiredCMs {
				if cm.Name == components.KubeVirtCASecretName {
					requiredCM = cm
				}
			}
			version, imageRegistry, id := getTargetVersionRegistryID(kv)
			injectOperatorMetadata(kv, &requiredCMs[0].ObjectMeta, version, imageRegistry, id, true)

			existingCM := requiredCM.DeepCopy()
			crt := createCrt()

			bundle, _, err := components.MergeCABundle(crt, []byte(cert.EncodeCertPEM(crt.Leaf)), time.Hour)
			Expect(err).ToNot(HaveOccurred())

			existingCM.Data = map[string]string{
				components.CABundleKey: string(bundle),
			}

			stores.ConfigMapCache.Add(existingCM)

			r := &Reconciler{
				kv:           kv,
				stores:       stores,
				virtClient:   clientset,
				k8sClient:    coreclientset,
				expectations: expectations,
			}

			_, err = r.createOrUpdateKubeVirtCAConfigMap(queue, crt, nil, duration, requiredCM)
			Expect(err).ToNot(HaveOccurred())
		})

		It("should patch ConfigMap on sync when not parsable", func() {
			notRSAParsableString := "something not parsable"
			requiredCMs := components.NewCAConfigMaps(operatorNamespace)
			var requiredCM *corev1.ConfigMap
			for _, cm := range requiredCMs {
				if cm.Name == components.KubeVirtCASecretName {
					requiredCM = cm
				}
			}
			version, imageRegistry, id := getTargetVersionRegistryID(kv)
			injectOperatorMetadata(kv, &requiredCM.ObjectMeta, version, imageRegistry, id, true)

			existingCM := requiredCM.DeepCopy()
			existingCM.Data = map[string]string{
				components.CABundleKey: notRSAParsableString,
			}
			stores.ConfigMapCache.Add(existingCM)

			r := &Reconciler{
				kv:           kv,
				stores:       stores,
				virtClient:   clientset,
				k8sClient:    coreclientset,
				expectations: expectations,
			}

			patched := false
			coreclientset.Fake.PrependReactor("patch", "configmaps", func(action testing.Action) (handled bool, ret runtime.Object, err error) {
				a := action.(testing.PatchActionImpl)
				patch, err := jsonpatch.DecodePatch(a.Patch)
				Expect(err).ToNot(HaveOccurred())

				obj, err := json.Marshal(existingCM)
				Expect(err).ToNot(HaveOccurred())

				obj, err = patch.Apply(obj)
				Expect(err).ToNot(HaveOccurred())

				pr := &corev1.ConfigMap{}
				Expect(json.Unmarshal(obj, existingCM)).To(Succeed())
				Expect(existingCM.Data[components.CABundleKey]).ToNot(Equal(notRSAParsableString))

				patched = true
				return true, pr, nil
			})

			crt := createCrt()

			_, err := r.createOrUpdateKubeVirtCAConfigMap(queue, crt, nil, duration, requiredCM)
			Expect(err).ToNot(HaveOccurred())
			Expect(patched).To(BeTrue())
		})

		It("should patch ConfigMap on sync when CA expired", func() {
			requiredCMs := components.NewCAConfigMaps(operatorNamespace)
			var requiredCM *corev1.ConfigMap
			for _, cm := range requiredCMs {
				if cm.Name == components.KubeVirtCASecretName {
					requiredCM = cm
				}
			}
			version, imageRegistry, id := getTargetVersionRegistryID(kv)
			injectOperatorMetadata(kv, &requiredCM.ObjectMeta, version, imageRegistry, id, true)

			existingCM := requiredCM.DeepCopy()
			crt := createCrt()

			bundle, _, err := components.MergeCABundle(crt, []byte(cert.EncodeCertPEM(crt.Leaf)), time.Hour)
			Expect(err).ToNot(HaveOccurred())

			existingCM.Data = map[string]string{
				components.CABundleKey: string(bundle),
			}
			stores.ConfigMapCache.Add(existingCM)

			r := &Reconciler{
				kv:           kv,
				stores:       stores,
				virtClient:   clientset,
				k8sClient:    coreclientset,
				expectations: expectations,
			}

			patched := false
			coreclientset.Fake.PrependReactor("patch", "configmaps", func(action testing.Action) (handled bool, ret runtime.Object, err error) {
				patched = true
				return true, &corev1.ConfigMap{}, nil
			})

			updatedCrt := createCrt()

			_, err = r.createOrUpdateKubeVirtCAConfigMap(queue, updatedCrt, nil, duration, requiredCM)
			Expect(err).ToNot(HaveOccurred())
			Expect(patched).To(BeTrue())
		})

		It("should create ConfigMap when it doesn't exist", func() {
			requiredCMs := components.NewCAConfigMaps(operatorNamespace)
			var requiredCM *corev1.ConfigMap
			for _, cm := range requiredCMs {
				if cm.Name == components.KubeVirtCASecretName {
					requiredCM = cm
				}
			}
			r := &Reconciler{
				kv:           kv,
				stores:       stores,
				virtClient:   clientset,
				k8sClient:    coreclientset,
				expectations: expectations,
			}
			created := false
			coreclientset.Fake.PrependReactor("create", "configmaps", func(action testing.Action) (handled bool, ret runtime.Object, err error) {
				created = true
				return true, &corev1.ConfigMap{}, nil
			})
			updatedCrt := createCrt()
			_, err := r.createOrUpdateKubeVirtCAConfigMap(queue, updatedCrt, nil, duration, requiredCM)
			Expect(err).ToNot(HaveOccurred())
			Expect(created).To(BeTrue())
		})

		It("should patch ConfigMap when external CA is added", func() {
			requiredCMs := components.NewCAConfigMaps(operatorNamespace)
			var requiredCM *corev1.ConfigMap
			for _, cm := range requiredCMs {
				if cm.Name == components.KubeVirtCASecretName {
					requiredCM = cm
				}
			}
			version, imageRegistry, id := getTargetVersionRegistryID(kv)
			injectOperatorMetadata(kv, &requiredCMs[0].ObjectMeta, version, imageRegistry, id, true)

			existingCM := requiredCM.DeepCopy()
			crt := createCrt()

			bundle, _, err := components.MergeCABundle(crt, []byte(cert.EncodeCertPEM(crt.Leaf)), time.Hour)
			Expect(err).ToNot(HaveOccurred())

			existingCM.Data = map[string]string{
				components.CABundleKey: string(bundle),
			}

			stores.ConfigMapCache.Add(existingCM)

			externalCrt := createCrt()
			externalBundle, _, err := components.MergeCABundle(externalCrt, []byte(cert.EncodeCertPEM(externalCrt.Leaf)), time.Hour)
			Expect(err).ToNot(HaveOccurred())
			externalCM := &corev1.ConfigMap{
				Name:      components.ExternalKubeVirtCAConfigMapName,
				Namespace: kv.Namespace,
				BinaryData: map[string][]byte{
					components.CABundleKey: externalBundle,
				},
				Data: map[string]string{
					components.CABundleKey: string(externalBundle),
				},
			}
			stores.ConfigMapCache.Add(externalCM)

			r := &Reconciler{
				kv:           kv,
				stores:       stores,
				virtClient:   clientset,
				k8sClient:    coreclientset,
				expectations: expectations,
			}
			externalCACerts := r.getRemotePublicCas()
			patched := false
			coreclientset.Fake.PrependReactor("patch", "configmaps", func(action testing.Action) (handled bool, ret runtime.Object, err error) {
				patched = true
				return true, &corev1.ConfigMap{}, nil
			})
			_, err = r.createOrUpdateKubeVirtCAConfigMap(queue, crt, externalCACerts, duration, requiredCM)
			Expect(err).ToNot(HaveOccurred())
			Expect(patched).To(BeTrue())
		})
	})

	Context("operator webhook certificates", func() {
		DescribeTable("should reconcile operator webhook trust with its serving certificate", func(existing, failCertificate, failWebhook bool) {
			const namespace = "operator-namespace"
			kv := &v1.KubeVirt{ObjectMeta: metav1.ObjectMeta{Name: "kubevirt", Namespace: namespace}}
			strategy := &certificateStrategy{
				configMaps: components.NewCAConfigMaps(namespace),
				webhook:    components.NewOpertorValidatingWebhookConfiguration(namespace),
			}
			strategy.FakeCertificateSecrets = append(components.NewCACertSecrets(namespace), components.NewCertSecrets(namespace, namespace)...)
			client := fake.NewSimpleClientset()
			stores := util.Stores{
				SecretCache:            cache.NewStore(cache.MetaNamespaceKeyFunc),
				ConfigMapCache:         cache.NewStore(cache.MetaNamespaceKeyFunc),
				ValidationWebhookCache: cache.NewStore(cache.MetaNamespaceKeyFunc),
				MutatingWebhookCache:   cache.NewStore(cache.MetaNamespaceKeyFunc),
			}
			expectations := &util.Expectations{
				Secrets:           controller.NewUIDTrackingControllerExpectations(controller.NewControllerExpectationsWithName("Secrets")),
				ConfigMap:         controller.NewUIDTrackingControllerExpectations(controller.NewControllerExpectationsWithName("ConfigMap")),
				ValidationWebhook: controller.NewUIDTrackingControllerExpectations(controller.NewControllerExpectationsWithName("ValidationWebhook")),
				MutatingWebhook:   controller.NewUIDTrackingControllerExpectations(controller.NewControllerExpectationsWithName("MutatingWebhook")),
			}
			if existing {
				// Recreating the CA must also recover an existing webhook and serving secret.
				oldCA := components.NewCACertSecrets(namespace)[0]
				Expect(components.PopulateSecretWithCertificate(oldCA, nil, &metav1.Duration{Duration: Duration7d})).To(Succeed())
				ca, err := components.LoadCertificates(oldCA)
				Expect(err).NotTo(HaveOccurred())
				secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: components.VirtOperatorCertSecretName, Namespace: namespace}}
				Expect(components.PopulateSecretWithCertificate(secret, ca, &metav1.Duration{Duration: Duration1d})).To(Succeed())
				_, err = client.CoreV1().Secrets(namespace).Create(context.Background(), secret, metav1.CreateOptions{})
				Expect(err).NotTo(HaveOccurred())
				Expect(stores.SecretCache.Add(secret.DeepCopy())).To(Succeed())
				webhook := strategy.webhook.DeepCopy()
				webhook.Generation = 1
				webhook.ResourceVersion = "1"
				injectOperatorMetadata(kv, &webhook.ObjectMeta, "", "", "", true)
				SetGeneration(&kv.Status.Generations, webhook)
				for i := range webhook.Webhooks {
					webhook.Webhooks[i].ClientConfig.CABundle = cert.EncodeCertPEM(ca.Leaf)
				}
				_, err = client.AdmissionregistrationV1().ValidatingWebhookConfigurations().Create(context.Background(), webhook, metav1.CreateOptions{})
				Expect(err).NotTo(HaveOccurred())
				Expect(stores.ValidationWebhookCache.Add(webhook.DeepCopy())).To(Succeed())
			}
			client.ClearActions()
			if failCertificate {
				client.PrependReactor("*", "secrets", func(action testing.Action) (bool, runtime.Object, error) {
					if create, ok := action.(testing.CreateAction); ok && create.GetObject().(*corev1.Secret).Name == components.VirtOperatorCertSecretName {
						return true, nil, fmt.Errorf("operator certificate creation failed")
					}
					if patch, ok := action.(testing.PatchAction); ok && patch.GetName() == components.VirtOperatorCertSecretName {
						return true, nil, fmt.Errorf("operator certificate rotation failed")
					}
					return false, nil, nil
				})
			}
			published := false
			client.PrependReactor("*", "validatingwebhookconfigurations", func(action testing.Action) (bool, runtime.Object, error) {
				var webhook *admissionregistrationv1.ValidatingWebhookConfiguration
				switch a := action.(type) {
				case testing.CreateAction:
					webhook = a.GetObject().(*admissionregistrationv1.ValidatingWebhookConfiguration)
				case testing.PatchAction:
					if failWebhook {
						return true, nil, fmt.Errorf("webhook update unavailable")
					}
					payload, err := jsonpatch.DecodePatch(a.GetPatch())
					Expect(err).NotTo(HaveOccurred())
					cached, _, _ := stores.ValidationWebhookCache.Get(strategy.webhook)
					original, err := json.Marshal(cached)
					Expect(err).NotTo(HaveOccurred())
					updated, err := payload.Apply(original)
					Expect(err).NotTo(HaveOccurred())
					webhook = &admissionregistrationv1.ValidatingWebhookConfiguration{}
					Expect(json.Unmarshal(updated, webhook)).To(Succeed())
				default:
					return false, nil, nil
				}
				if !existing {
					Expect(failCertificate).To(BeFalse(), "must not enable a new webhook without a certificate")
				}
				obj, err := client.Tracker().Get(corev1.SchemeGroupVersion.WithResource("secrets"), namespace, components.VirtOperatorCertSecretName)
				Expect(err).NotTo(HaveOccurred(), "the serving secret must exist when the webhook is published")
				servingCert, err := components.LoadCertificates(obj.(*corev1.Secret))
				Expect(err).NotTo(HaveOccurred())
				for _, wh := range webhook.Webhooks {
					roots := x509.NewCertPool()
					Expect(roots.AppendCertsFromPEM(wh.ClientConfig.CABundle)).To(BeTrue())
					_, err = servingCert.Leaf.Verify(x509.VerifyOptions{Roots: roots, DNSName: components.VirtOperatorServiceName + "." + namespace + ".svc"})
					Expect(err).NotTo(HaveOccurred(), "the published CA bundle must trust the operator serving certificate")
				}
				published = true
				return false, nil, nil
			})
			r := &Reconciler{kv: kv, kvKey: namespace + "/kubevirt", targetStrategy: strategy, stores: stores, k8sClient: client, expectations: expectations}
			queue := workqueue.NewTypedRateLimitingQueue[string](workqueue.DefaultTypedControllerRateLimiter[string]())
			defer queue.ShutDown()
			err := r.createOrUpdateComponentsWithCertificates(queue)
			if failWebhook {
				Expect(err).To(MatchError(ContainSubstring("webhook update unavailable")))
				Expect(published).To(BeFalse())
				for _, action := range client.Actions() {
					if a, ok := action.(testing.PatchAction); ok && a.GetResource().Resource == "secrets" {
						Expect(a.GetName()).NotTo(Equal(components.VirtOperatorCertSecretName),
							"the serving secret must not be changed until trust is staged")
					}
				}
			} else if failCertificate {
				Expect(err).To(MatchError(ContainSubstring("operator certificate")))
				Expect(published).To(Equal(existing))
			} else {
				Expect(err).NotTo(HaveOccurred())
				Expect(published).To(BeTrue())
				writes := 0
				for _, action := range client.Actions() {
					if a, ok := action.(testing.CreateAction); ok && a.GetResource().Resource == "secrets" && a.GetObject().(*corev1.Secret).Name == components.VirtOperatorCertSecretName {
						writes++
					}
					if a, ok := action.(testing.PatchAction); ok && a.GetResource().Resource == "secrets" && a.GetName() == components.VirtOperatorCertSecretName {
						writes++
					}
				}
				Expect(writes).To(Equal(1), "reconcile the operator certificate exactly once per pass")
				serving, err := client.CoreV1().Secrets(namespace).Get(context.Background(), components.VirtOperatorCertSecretName, metav1.GetOptions{})
				Expect(err).NotTo(HaveOccurred())
				active, err := client.AdmissionregistrationV1().ValidatingWebhookConfigurations().Get(context.Background(), strategy.webhook.Name, metav1.GetOptions{})
				Expect(err).NotTo(HaveOccurred())
				certPair, err := components.LoadCertificates(serving)
				Expect(err).NotTo(HaveOccurred())
				for _, wh := range active.Webhooks {
					roots := x509.NewCertPool()
					Expect(roots.AppendCertsFromPEM(wh.ClientConfig.CABundle)).To(BeTrue())
					_, err := certPair.Leaf.Verify(x509.VerifyOptions{Roots: roots, DNSName: components.VirtOperatorServiceName + "." + namespace + ".svc"})
					Expect(err).NotTo(HaveOccurred(), "the updated serving certificate must remain trusted")
				}
			}
		},
			Entry("on installation", false, false, false),
			Entry("after CA recreation with an existing webhook", true, false, false),
			Entry("when certificate creation fails", false, true, false),
			Entry("when certificate rotation fails", true, true, false),
			Entry("when staging webhook trust returns an API error", true, false, true),
		)
	})

	Context("certificate secrets", func() {
		It("should apply an install strategy that still carries the removed backup CA secret", func() {
			const operatorNamespace = "opNamespace"
			coreclientset := fake.NewSimpleClientset()
			stores := util.Stores{SecretCache: cache.NewStore(cache.DeletionHandlingMetaNamespaceKeyFunc)}
			expectations := &util.Expectations{
				Secrets: controller.NewUIDTrackingControllerExpectations(controller.NewControllerExpectationsWithName("Secrets")),
			}
			caKeyPair, err := triple.NewCA("kubevirt.io", time.Hour)
			Expect(err).ToNot(HaveOccurred())
			caCert := &tls.Certificate{Leaf: caKeyPair.Cert, PrivateKey: caKeyPair.Key}

			backupCASecret := &corev1.Secret{Name: "kubevirt-backup-ca", Namespace: operatorNamespace}
			apiSecret := &corev1.Secret{Name: components.VirtApiCertSecretName, Namespace: operatorNamespace}

			r := &Reconciler{
				kv:             &v1.KubeVirt{Name: "kubevirt", Namespace: operatorNamespace},
				targetStrategy: &fakestrategy.FakeStrategy{FakeCertificateSecrets: []*corev1.Secret{backupCASecret, apiSecret}},
				stores:         stores,
				k8sClient:      coreclientset,
				expectations:   expectations,
			}

			queue := workqueue.NewTypedRateLimitingQueue[string](workqueue.DefaultTypedControllerRateLimiter[string]())
			duration := &metav1.Duration{Duration: time.Hour}
			Expect(r.createOrUpdateCertificateSecrets(queue, caCert, duration, duration, duration)).To(Succeed())

			secrets, err := coreclientset.CoreV1().Secrets(operatorNamespace).List(context.Background(), metav1.ListOptions{})
			Expect(err).ToNot(HaveOccurred())
			Expect(secrets.Items).To(ConsistOf(HaveField("Name", components.VirtApiCertSecretName)))
		})
	})

	Context("should reconcile service account", func() {

		newServiceAccount := func() *corev1.ServiceAccount {
			return &corev1.ServiceAccount{
				APIVersion: "v1",
				Kind:       "ServiceAccount",
				Namespace:  "namespace",
				Name:       "name",
			}
		}

		var clientset *kubecli.MockKubevirtClient
		var ctrl *gomock.Controller
		var coreclientset *fake.Clientset
		var expectations *util.Expectations
		var kv *v1.KubeVirt
		var stores util.Stores

		BeforeEach(func() {
			ctrl = gomock.NewController(GinkgoT())
			kvInterface := kubecli.NewMockKubeVirtInterface(ctrl)
			coreclientset = fake.NewSimpleClientset()

			coreclientset.Fake.PrependReactor("*", "*", func(action testing.Action) (handled bool, obj runtime.Object, err error) {
				Expect(action).To(BeNil())
				return true, nil, nil
			})

			stores = util.Stores{}
			stores.ServiceAccountCache = cache.NewStore(cache.DeletionHandlingMetaNamespaceKeyFunc)
			stores.InstallStrategyConfigMapCache = cache.NewStore(cache.MetaNamespaceKeyFunc)

			expectations = &util.Expectations{}

			clientset = kubecli.NewMockKubevirtClient(ctrl)
			clientset.EXPECT().KubeVirt(Namespace).Return(kvInterface).AnyTimes()

			kv = &v1.KubeVirt{}
		})

		It("should not patch ServiceAccount on sync when they are equal", func() {

			pr := newServiceAccount()

			version, imageRegistry, id := getTargetVersionRegistryID(kv)
			injectOperatorMetadata(kv, &pr.ObjectMeta, version, imageRegistry, id, true)

			stores.ServiceAccountCache.Add(pr)

			r := &Reconciler{
				kv:           kv,
				stores:       stores,
				virtClient:   clientset,
				k8sClient:    coreclientset,
				expectations: expectations,
			}

			Expect(r.createOrUpdateServiceAccount(pr)).To(Succeed())
		})

		It("should patch ServiceAccount on sync when they are not equal", func() {
			pr := newServiceAccount()
			version, imageRegistry, id := getTargetVersionRegistryID(kv)
			injectOperatorMetadata(kv, &pr.ObjectMeta, version, imageRegistry, id, true)

			stores.ServiceAccountCache.Add(pr)

			r := &Reconciler{
				kv:           kv,
				stores:       stores,
				virtClient:   clientset,
				k8sClient:    coreclientset,
				expectations: expectations,
			}

			requiredPR := pr.DeepCopy()
			newAnnotation := map[string]string{
				"something": "new",
			}
			requiredPR.ObjectMeta.Annotations = newAnnotation

			patched := false
			coreclientset.Fake.PrependReactor("patch", "serviceaccounts", func(action testing.Action) (handled bool, ret runtime.Object, err error) {
				a := action.(testing.PatchActionImpl)
				patch, err := jsonpatch.DecodePatch(a.Patch)
				Expect(err).ToNot(HaveOccurred())

				patched = true

				obj, err := json.Marshal(pr)
				Expect(err).ToNot(HaveOccurred())

				obj, err = patch.Apply(obj)
				Expect(err).ToNot(HaveOccurred())

				pr := &corev1.ServiceAccount{}
				Expect(json.Unmarshal(obj, pr)).To(Succeed())
				Expect(pr.ObjectMeta.Annotations).To(Equal(newAnnotation))

				return true, pr, nil
			})

			Expect(r.createOrUpdateServiceAccount(requiredPR)).To(Succeed())
			Expect(patched).To(BeTrue())
		})
	})

	Context("APIServices", func() {
		DescribeTable("should compare APIService references using the default HTTPS port",
			func(desiredPort, cachedPort *int32, changeMetadata, expectPatch bool) {
				kv := &v1.KubeVirt{}
				desired := components.NewVirtAPIAPIServices(Namespace)[0]
				injectOperatorMetadata(kv, &desired.ObjectMeta, "", "", "", true)
				cached := desired.DeepCopy()
				desired.Spec.Service.Port = desiredPort
				cached.Spec.Service.Port = cachedPort
				if changeMetadata {
					desired.Labels["test-label"] = "updated"
				}
				expected := desired.DeepCopy()
				if expected.Spec.Service.Port == nil {
					expected.Spec.Service.Port = new(int32(443))
				}
				originalCached := cached.DeepCopy()
				store := cache.NewStore(cache.MetaNamespaceKeyFunc)
				Expect(store.Add(cached)).To(Succeed())
				client := install.NewMockAPIServiceInterface(gomock.NewController(GinkgoT()))
				if expectPatch {
					client.EXPECT().Patch(gomock.Any(), desired.Name, types.JSONPatchType, gomock.Any(), metav1.PatchOptions{}).
						DoAndReturn(func(
							_ context.Context, _ string, _ types.PatchType, payload []byte, _ metav1.PatchOptions, _ ...string,
						) (*apiregv1.APIService, error) {
							ops, err := jsonpatch.DecodePatch(payload)
							Expect(err).NotTo(HaveOccurred())
							original, err := json.Marshal(originalCached)
							Expect(err).NotTo(HaveOccurred())
							patched, err := ops.Apply(original)
							Expect(err).NotTo(HaveOccurred())
							actual := &apiregv1.APIService{}
							Expect(json.Unmarshal(patched, actual)).To(Succeed())
							Expect(actual.Spec.Service.Port).To(Equal(expected.Spec.Service.Port))
							Expect(actual.Labels).To(Equal(expected.Labels))
							return actual, nil
						})
				}
				r := &Reconciler{kv: kv, stores: util.Stores{APIServiceCache: store}, aggregatorclient: client}
				Expect(r.createOrUpdateAPIService(desired, nil)).To(Succeed())
				Expect(cached).To(Equal(originalCached), "defaulting and metadata merging must not mutate the informer cache")
			},
			Entry("omitted port equals 443", nil, new(int32(443)), false, false),
			Entry("non-default observed port is repaired", nil, new(int32(8443)), false, true),
			Entry("explicit non-default port is enforced", new(int32(8443)), new(int32(443)), false, true),
			Entry("explicit matching port is unchanged", new(int32(8443)), new(int32(8443)), false, false),
			Entry("metadata drift is repaired without modifying cached metadata", nil, new(int32(443)), true, true),
		)
	})

	Context("should handle service endpoint updates", func() {

		config := getConfig("fake-registry", "v9.9.9")

		DescribeTable("with either patch",
			func(cachedService *corev1.Service,
				targetService *corev1.Service,
				expectLabelsAnnotationsPatch bool,
				expectSpecPatch bool) {

				Expect(hasImmutableFieldChanged(targetService, cachedService)).To(BeFalse())
				ops, err := generateServicePatch(cachedService, targetService)
				Expect(err).ToNot(HaveOccurred())
				if !expectLabelsAnnotationsPatch && !expectSpecPatch {
					Expect(ops).To(BeEmpty())
				}

				if expectLabelsAnnotationsPatch {
					Expect(string(ops)).To(ContainSubstring("/metadata/labels"))
					Expect(string(ops)).To(ContainSubstring("/metadata/annotations"))
				}

				if expectSpecPatch {
					Expect(string(ops)).To(ContainSubstring("/spec"))
				}

				if !expectSpecPatch && !expectLabelsAnnotationsPatch {
					Expect(ops).To(BeEmpty())
				}
			},
			Entry("should do nothing if cached service has ClusterIP set and target does not (clusterIP is dynamically assigned when empty)",
				&corev1.Service{
					Annotations: map[string]string{
						v1.InstallStrategyVersionAnnotation:    config.GetKubeVirtVersion(),
						v1.InstallStrategyRegistryAnnotation:   config.GetImageRegistry(),
						v1.InstallStrategyIdentifierAnnotation: config.GetDeploymentID(),
						v1.KubeVirtGenerationAnnotation:        "1",
					},
					Labels: map[string]string{
						v1.ManagedByLabel: v1.ManagedByLabelOperatorValue,
					},
					Spec: corev1.ServiceSpec{
						ClusterIP: "2.2.2.2",
						Type:      corev1.ServiceTypeClusterIP,
					},
				},
				&corev1.Service{
					Annotations: map[string]string{
						v1.InstallStrategyVersionAnnotation:    config.GetKubeVirtVersion(),
						v1.InstallStrategyRegistryAnnotation:   config.GetImageRegistry(),
						v1.InstallStrategyIdentifierAnnotation: config.GetDeploymentID(),
						v1.KubeVirtGenerationAnnotation:        "1",
					},
					Labels: map[string]string{
						v1.ManagedByLabel: v1.ManagedByLabelOperatorValue,
					},
					Spec: corev1.ServiceSpec{
						Type: corev1.ServiceTypeClusterIP,
					},
				},
				false, false),
			Entry("should update labels, annotations on update",
				&corev1.Service{
					Annotations: map[string]string{
						v1.InstallStrategyVersionAnnotation:    "oldversion",
						v1.InstallStrategyRegistryAnnotation:   "oldversion",
						v1.InstallStrategyIdentifierAnnotation: config.GetDeploymentID(),
					},
					Labels: map[string]string{
						v1.ManagedByLabel: v1.ManagedByLabelOperatorValue,
					},
					Spec: corev1.ServiceSpec{
						Selector: map[string]string{
							"prometheus.kubevirt.io": "true",
						},
						Ports: []corev1.ServicePort{
							{
								Name: "old",
								Port: 444,
								TargetPort: intstr.IntOrString{
									Type:   intstr.Int,
									IntVal: 8444,
								},
								Protocol: corev1.ProtocolTCP,
							},
						},
						Type: corev1.ServiceTypeClusterIP,
					},
				},
				&corev1.Service{
					Annotations: map[string]string{
						v1.InstallStrategyVersionAnnotation:    config.GetKubeVirtVersion(),
						v1.InstallStrategyRegistryAnnotation:   config.GetImageRegistry(),
						v1.InstallStrategyIdentifierAnnotation: config.GetDeploymentID(),
					},
					Labels: map[string]string{
						v1.ManagedByLabel: v1.ManagedByLabelOperatorValue,
					},
					Spec: corev1.ServiceSpec{
						Selector: map[string]string{
							"prometheus.kubevirt.io": "true",
						},
						Ports: []corev1.ServicePort{
							{
								Name: "old",
								Port: 444,
								TargetPort: intstr.IntOrString{
									Type:   intstr.Int,
									IntVal: 8444,
								},
								Protocol: corev1.ProtocolTCP,
							},
						},
						Type: corev1.ServiceTypeClusterIP,
					},
				},
				true, false),
			Entry("no-op with identical specs",
				&corev1.Service{
					Annotations: map[string]string{
						v1.InstallStrategyVersionAnnotation:    config.GetKubeVirtVersion(),
						v1.InstallStrategyRegistryAnnotation:   config.GetImageRegistry(),
						v1.InstallStrategyIdentifierAnnotation: config.GetDeploymentID(),
						v1.KubeVirtGenerationAnnotation:        "1",
					},
					Labels: map[string]string{
						v1.ManagedByLabel: v1.ManagedByLabelOperatorValue,
					},
					Spec: corev1.ServiceSpec{
						Selector: map[string]string{
							v1.AppLabel: "virt-api",
						},
						Ports: []corev1.ServicePort{
							{
								Port: 443,
								TargetPort: intstr.IntOrString{
									Type:   intstr.Int,
									IntVal: 8443,
								},
								Protocol: corev1.ProtocolTCP,
							},
							{
								Name: "metrics",
								Port: 443,
								TargetPort: intstr.IntOrString{
									Type:   intstr.String,
									StrVal: "metrics",
								},
								Protocol: corev1.ProtocolTCP,
							},
						},
						Type: corev1.ServiceTypeClusterIP,
					},
				},
				&corev1.Service{
					Annotations: map[string]string{
						v1.InstallStrategyVersionAnnotation:    config.GetKubeVirtVersion(),
						v1.InstallStrategyRegistryAnnotation:   config.GetImageRegistry(),
						v1.InstallStrategyIdentifierAnnotation: config.GetDeploymentID(),
						v1.KubeVirtGenerationAnnotation:        "1",
					},
					Labels: map[string]string{
						v1.ManagedByLabel: v1.ManagedByLabelOperatorValue,
					},
					Spec: corev1.ServiceSpec{
						Selector: map[string]string{
							v1.AppLabel: "virt-api",
						},
						Ports: []corev1.ServicePort{
							{
								Port: 443,
								TargetPort: intstr.IntOrString{
									Type:   intstr.Int,
									IntVal: 8443,
								},
								Protocol: corev1.ProtocolTCP,
							},
							{
								Name: "metrics",
								Port: 443,
								TargetPort: intstr.IntOrString{
									Type:   intstr.String,
									StrVal: "metrics",
								},
								Protocol: corev1.ProtocolTCP,
							},
						},
						Type: corev1.ServiceTypeClusterIP,
					},
				},
				false, false),
			Entry("should patch spec when selectors differ",
				&corev1.Service{
					Annotations: map[string]string{
						v1.InstallStrategyVersionAnnotation:    "old",
						v1.InstallStrategyRegistryAnnotation:   "old",
						v1.InstallStrategyIdentifierAnnotation: "old",
					},
					Labels: map[string]string{
						v1.ManagedByLabel: v1.ManagedByLabelOperatorValue,
					},
					Spec: corev1.ServiceSpec{
						Selector: map[string]string{
							v1.AppLabel: "virt-api",
						},
						Ports: []corev1.ServicePort{
							{
								Port: 443,
								TargetPort: intstr.IntOrString{
									Type:   intstr.Int,
									IntVal: 8443,
								},
								Protocol: corev1.ProtocolTCP,
							},
							{
								Name: "metrics",
								Port: 443,
								TargetPort: intstr.IntOrString{
									Type:   intstr.String,
									StrVal: "metrics",
								},
								Protocol: corev1.ProtocolTCP,
							},
						},
						Type: corev1.ServiceTypeClusterIP,
					},
				},
				&corev1.Service{
					Annotations: map[string]string{
						v1.InstallStrategyVersionAnnotation:    config.GetKubeVirtVersion(),
						v1.InstallStrategyRegistryAnnotation:   config.GetImageRegistry(),
						v1.InstallStrategyIdentifierAnnotation: config.GetDeploymentID(),
					},
					Labels: map[string]string{
						v1.ManagedByLabel: v1.ManagedByLabelOperatorValue,
					},
					Spec: corev1.ServiceSpec{
						Selector: map[string]string{
							"somenew-selector": "val",
						},
						Ports: []corev1.ServicePort{
							{
								Port: 443,
								TargetPort: intstr.IntOrString{
									Type:   intstr.Int,
									IntVal: 8443,
								},
								Protocol: corev1.ProtocolTCP,
							},
							{
								Name: "metrics",
								Port: 443,
								TargetPort: intstr.IntOrString{
									Type:   intstr.String,
									StrVal: "metrics",
								},
								Protocol: corev1.ProtocolTCP,
							},
						},
						Type: corev1.ServiceTypeClusterIP,
					},
				},
				true, true),
		)

		DescribeTable("complete replacement",
			func(cachedService *corev1.Service,
				targetService *corev1.Service) {

				shouldDeleteAndReplace := hasImmutableFieldChanged(targetService, cachedService)
				Expect(shouldDeleteAndReplace).To(BeTrue())
			},
			Entry("should delete and recreate service if of mixed 'type'.",
				&corev1.Service{
					Annotations: map[string]string{
						v1.KubeVirtGenerationAnnotation: "1",
					},
					Spec: corev1.ServiceSpec{
						Type: corev1.ServiceTypeClusterIP,
					},
				},
				&corev1.Service{
					Annotations: map[string]string{
						v1.KubeVirtGenerationAnnotation: "1",
					},
					Spec: corev1.ServiceSpec{
						Type: corev1.ServiceTypeNodePort,
					},
				}),
			Entry("should delete and recreate service if not of type ClusterIP.",
				&corev1.Service{
					Annotations: map[string]string{
						v1.KubeVirtGenerationAnnotation: "1",
					},
					Spec: corev1.ServiceSpec{
						Type: corev1.ServiceTypeNodePort,
					},
				},
				&corev1.Service{
					Annotations: map[string]string{
						v1.KubeVirtGenerationAnnotation: "1",
					},
					Spec: corev1.ServiceSpec{
						Type: corev1.ServiceTypeNodePort,
					},
				}),
			Entry("should delete and recreate service if ClusterIP changes (clusterIP is not mutable)",
				&corev1.Service{
					Annotations: map[string]string{
						v1.KubeVirtGenerationAnnotation: "1",
					},
					Spec: corev1.ServiceSpec{
						ClusterIP: "2.2.2.2",
						Type:      corev1.ServiceTypeClusterIP,
					},
				},
				&corev1.Service{
					Annotations: map[string]string{
						v1.KubeVirtGenerationAnnotation: "1",
					},
					Spec: corev1.ServiceSpec{
						ClusterIP: "1.1.1.1",
						Type:      corev1.ServiceTypeClusterIP,
					},
				}),
		)
	})

	Context("update synchronization address when lease changes", func() {
		var (
			kubevirtClient *kubecli.MockKubevirtClient
			reconciler     *Reconciler
			kv             *v1.KubeVirt
			stores         util.Stores
			clientset      *fake.Clientset
		)

		BeforeEach(func() {
			ctrl := gomock.NewController(GinkgoT())
			clientset = fake.NewSimpleClientset()

			stores = util.Stores{}
			stores.ConfigMapCache = cache.NewStore(cache.DeletionHandlingMetaNamespaceKeyFunc)
			stores.InstallStrategyConfigMapCache = cache.NewStore(cache.MetaNamespaceKeyFunc)
			stores.SynchronizationServiceCache = cache.NewStore(cache.MetaNamespaceKeyFunc)
			stores.SynchronizationIngressCache = cache.NewStore(cache.MetaNamespaceKeyFunc)
			stores.SynchronizationRouteCache = cache.NewStore(cache.MetaNamespaceKeyFunc)

			expectations := &util.Expectations{}
			kv = &v1.KubeVirt{
				Name:      "kubevirt",
				Namespace: "kubevirt",
				Spec: v1.KubeVirtSpec{
					Configuration: v1.KubeVirtConfiguration{
						DeveloperConfiguration: &v1.DeveloperConfiguration{
							FeatureGates: []string{
								featuregate.DecentralizedLiveMigration,
							},
						},
					},
				},
				Status: v1.KubeVirtStatus{},
			}
			kvInterface := kubecli.NewMockKubeVirtInterface(ctrl)

			kubevirtClient = kubecli.NewMockKubevirtClient(ctrl)
			kubevirtClient.EXPECT().KubeVirt(Namespace).Return(kvInterface).AnyTimes()

			reconciler = &Reconciler{
				kv:           kv,
				stores:       stores,
				virtClient:   kubevirtClient,
				k8sClient:    clientset,
				expectations: expectations,
				recorder:     record.NewFakeRecorder(100),
			}
		})
		createLease := func(holder string) *coordinationv1.Lease {
			return &coordinationv1.Lease{
				Name:      components.VirtSynchronizationControllerName,
				Namespace: kubevirtNamespace,
				Spec: coordinationv1.LeaseSpec{
					HolderIdentity: new(holder),
				},
			}
		}

		It("should not populate synchronization address, if feature gate disabled", func() {
			kv.Spec.Configuration.DeveloperConfiguration.FeatureGates = []string{}
			Expect(kv.Status.SynchronizationAddresses).To(BeNil())
			err := reconciler.updateSynchronizationAddress()
			Expect(err).ToNot(HaveOccurred())
			Expect(kv.Status.SynchronizationAddresses).To(BeNil())
		})

		It("should not populate synchronization address, if no lease found", func() {
			Expect(kv.Status.SynchronizationAddresses).To(BeNil())
			err := reconciler.updateSynchronizationAddress()
			Expect(err).ToNot(HaveOccurred())
			Expect(kv.Status.SynchronizationAddresses).To(BeNil())
		})

		It("should not populate synchronization address, if lease has no holder", func() {
			lease := createLease("")
			lease.Spec.HolderIdentity = nil
			lease, err := clientset.CoordinationV1().Leases(kubevirtNamespace).Create(context.Background(), lease, metav1.CreateOptions{})
			Expect(err).ToNot(HaveOccurred())
			Expect(kv.Status.SynchronizationAddresses).To(BeNil())
			err = reconciler.updateSynchronizationAddress()
			Expect(err).ToNot(HaveOccurred())
			Expect(kv.Status.SynchronizationAddresses).To(BeNil())
		})

		DescribeTable("update kubevirt synchronization address", func(synchronizationPod *corev1.Pod, port, expectedAddress string) {
			lease := createLease(synchronizationControllerPodName)
			lease, err := clientset.CoordinationV1().Leases(kubevirtNamespace).Create(context.Background(), lease, metav1.CreateOptions{})
			Expect(err).ToNot(HaveOccurred())
			if port != "" {
				kv.Spec.SynchronizationPort = port
			}
			if synchronizationPod != nil {
				synchronizationPod, err = clientset.CoreV1().Pods(kubevirtNamespace).Create(context.Background(), synchronizationPod, metav1.CreateOptions{})
				Expect(kv.Status.SynchronizationAddresses).To(BeNil())
			}
			err = reconciler.updateSynchronizationAddress()
			Expect(err).ToNot(HaveOccurred())
			if expectedAddress != "" {
				Expect(kv.Status.SynchronizationAddresses).ToNot(BeNil())
				Expect(kv.Status.SynchronizationAddresses[0]).To(Equal(expectedAddress))
			} else {
				Expect(kv.Status.SynchronizationAddresses).To(BeNil())
			}
		},
			Entry("should not populate synchronization address, if no pod found", nil, "", ""),
			Entry("should not populate synchronization address, if pod is terminating", &corev1.Pod{
				Name:              synchronizationControllerPodName,
				Namespace:         kubevirtNamespace,
				DeletionTimestamp: new(metav1.Now()),
				Status: corev1.PodStatus{
					PodIPs: []corev1.PodIP{
						{
							IP: "1.1.1.1",
						},
					},
				},
			}, "", ""),
			Entry("if pod found without migration network, without ip address", &corev1.Pod{
				Name:      synchronizationControllerPodName,
				Namespace: kubevirtNamespace,
				Status:    corev1.PodStatus{},
			}, "", ""),
			Entry("if pod found without migration network, but with ip address", &corev1.Pod{
				Name:      synchronizationControllerPodName,
				Namespace: kubevirtNamespace,
				Status: corev1.PodStatus{
					PodIPs: []corev1.PodIP{
						{
							IP: "1.1.1.1",
						},
					},
				},
			}, "", "1.1.1.1:9185"),
			Entry("if pod found with migration network, use the migration ip address", &corev1.Pod{
				Name:      synchronizationControllerPodName,
				Namespace: kubevirtNamespace,
				Annotations: map[string]string{
					networkv1.NetworkAttachmentAnnot: networkAnnotationValue,
					networkv1.NetworkStatusAnnot:     networkStatusAnnotationValue,
				},
				Status: corev1.PodStatus{
					PodIPs: []corev1.PodIP{
						{
							IP: "1.1.1.1",
						},
					},
				},
			}, "", "2.2.2.2:9185"),
			Entry("if pod found with migration network, use the migration ip address, and defined port", &corev1.Pod{
				Name:      synchronizationControllerPodName,
				Namespace: kubevirtNamespace,
				Annotations: map[string]string{
					networkv1.NetworkAttachmentAnnot: networkAnnotationValue,
					networkv1.NetworkStatusAnnot:     networkStatusAnnotationValue,
				},
				Status: corev1.PodStatus{
					PodIPs: []corev1.PodIP{
						{
							IP: "1.1.1.1",
						},
					},
				},
			}, "1234", "2.2.2.2:1234"),
			Entry("if pod found with IPv6 address, address should be bracket-wrapped", &corev1.Pod{
				Name:      synchronizationControllerPodName,
				Namespace: kubevirtNamespace,
				Status: corev1.PodStatus{
					PodIPs: []corev1.PodIP{
						{
							IP: "fd02:0:0:1::cb",
						},
					},
				},
			}, "", "[fd02:0:0:1::cb]:9185"),
		)

		It("should not advertise crosscluster IP unless Proxy datapath is enabled", func() {
			lease := createLease(synchronizationControllerPodName)
			_, err := clientset.CoordinationV1().Leases(kubevirtNamespace).Create(context.Background(), lease, metav1.CreateOptions{})
			Expect(err).ToNot(HaveOccurred())

			kv.Spec.Configuration.DeveloperConfiguration.FeatureGates = []string{
				featuregate.DecentralizedLiveMigration,
				featuregate.CrossClusterMigrationProxy,
			}
			// datapath unset → Direct; crosscluster0 on pod must not be advertised
			pod := &corev1.Pod{
				Name:      synchronizationControllerPodName,
				Namespace: kubevirtNamespace,
				Annotations: map[string]string{
					networkv1.NetworkStatusAnnot: `[
                          {"name":"cbr0","interface":"eth0","ips":["10.244.0.1"],"default":true},
                          {"name":"kubevirt/crosscluster-cni","interface":"crosscluster0","ips":["172.22.42.12"]}
                        ]`,
				},
				Status: corev1.PodStatus{
					PodIPs: []corev1.PodIP{{IP: "10.244.0.1"}},
				},
			}
			_, err = clientset.CoreV1().Pods(kubevirtNamespace).Create(context.Background(), pod, metav1.CreateOptions{})
			Expect(err).ToNot(HaveOccurred())

			err = reconciler.updateSynchronizationAddress()
			Expect(err).ToNot(HaveOccurred())
			Expect(kv.Status.SynchronizationAddresses).To(Equal([]string{"10.244.0.1:9185"}))
		})

		It("should not advertise pod IP when crossClusterNetwork is set but crosscluster0 is missing", func() {
			lease := createLease(synchronizationControllerPodName)
			_, err := clientset.CoordinationV1().Leases(kubevirtNamespace).Create(context.Background(), lease, metav1.CreateOptions{})
			Expect(err).ToNot(HaveOccurred())

			datapath := v1.DecentralizedLiveMigrationDatapathProxy
			kv.Spec.Configuration.DeveloperConfiguration.FeatureGates = []string{
				featuregate.DecentralizedLiveMigration,
				featuregate.CrossClusterMigrationProxy,
			}
			kv.Spec.Configuration.MigrationConfiguration = &v1.MigrationConfiguration{
				DecentralizedLiveMigrationDatapath: &datapath,
				CrossClusterNetwork:                new("kubevirt/crosscluster-cni"),
			}
			pod := &corev1.Pod{
				Name:      synchronizationControllerPodName,
				Namespace: kubevirtNamespace,
				Status: corev1.PodStatus{
					PodIPs: []corev1.PodIP{{IP: "10.244.0.1"}},
				},
			}
			_, err = clientset.CoreV1().Pods(kubevirtNamespace).Create(context.Background(), pod, metav1.CreateOptions{})
			Expect(err).ToNot(HaveOccurred())

			err = reconciler.updateSynchronizationAddress()
			Expect(err).ToNot(HaveOccurred())
			Expect(kv.Status.SynchronizationAddresses).To(BeNil())
		})

		It("should advertise crosscluster IP when Proxy datapath is enabled", func() {
			lease := createLease(synchronizationControllerPodName)
			_, err := clientset.CoordinationV1().Leases(kubevirtNamespace).Create(context.Background(), lease, metav1.CreateOptions{})
			Expect(err).ToNot(HaveOccurred())

			datapath := v1.DecentralizedLiveMigrationDatapathProxy
			kv.Spec.Configuration.DeveloperConfiguration.FeatureGates = []string{
				featuregate.DecentralizedLiveMigration,
				featuregate.CrossClusterMigrationProxy,
			}
			kv.Spec.Configuration.MigrationConfiguration = &v1.MigrationConfiguration{
				DecentralizedLiveMigrationDatapath: &datapath,
				CrossClusterNetwork:                new("kubevirt/crosscluster-cni"),
			}
			pod := &corev1.Pod{
				Name:      synchronizationControllerPodName,
				Namespace: kubevirtNamespace,
				Annotations: map[string]string{
					networkv1.NetworkStatusAnnot: `[
                          {"name":"cbr0","interface":"eth0","ips":["10.244.0.1"],"default":true},
                          {"name":"kubevirt/crosscluster-cni","interface":"crosscluster0","ips":["172.22.42.12"]}
                        ]`,
				},
				Status: corev1.PodStatus{
					PodIPs: []corev1.PodIP{{IP: "10.244.0.1"}},
				},
			}
			_, err = clientset.CoreV1().Pods(kubevirtNamespace).Create(context.Background(), pod, metav1.CreateOptions{})
			Expect(err).ToNot(HaveOccurred())

			err = reconciler.updateSynchronizationAddress()
			Expect(err).ToNot(HaveOccurred())
			Expect(kv.Status.SynchronizationAddresses).To(Equal([]string{"172.22.42.12:9185"}))
		})

		It("should advertise pod IP not migration0 when Proxy is enabled without crossClusterNetwork", func() {
			lease := createLease(synchronizationControllerPodName)
			_, err := clientset.CoordinationV1().Leases(kubevirtNamespace).Create(context.Background(), lease, metav1.CreateOptions{})
			Expect(err).ToNot(HaveOccurred())

			datapath := v1.DecentralizedLiveMigrationDatapathProxy
			kv.Spec.Configuration.DeveloperConfiguration.FeatureGates = []string{
				featuregate.DecentralizedLiveMigration,
				featuregate.CrossClusterMigrationProxy,
			}
			kv.Spec.Configuration.MigrationConfiguration = &v1.MigrationConfiguration{
				DecentralizedLiveMigrationDatapath: &datapath,
				Network:                            new("kubevirt/lm-network"),
			}
			pod := &corev1.Pod{
				Name:      synchronizationControllerPodName,
				Namespace: kubevirtNamespace,
				Annotations: map[string]string{
					networkv1.NetworkAttachmentAnnot: networkAnnotationValue,
					networkv1.NetworkStatusAnnot:     networkStatusAnnotationValue,
				},
				Status: corev1.PodStatus{
					PodIPs: []corev1.PodIP{{IP: "10.244.0.1"}},
				},
			}
			_, err = clientset.CoreV1().Pods(kubevirtNamespace).Create(context.Background(), pod, metav1.CreateOptions{})
			Expect(err).ToNot(HaveOccurred())

			err = reconciler.updateSynchronizationAddress()
			Expect(err).ToNot(HaveOccurred())
			Expect(kv.Status.SynchronizationAddresses).To(Equal([]string{"10.244.0.1:9185"}))
		})

		Context("synchronization endpoint discovery via labeled resources", func() {
			enableProxyWithoutCrossCluster := func() {
				datapath := v1.DecentralizedLiveMigrationDatapathProxy
				kv.Spec.Configuration.DeveloperConfiguration.FeatureGates = []string{
					featuregate.DecentralizedLiveMigration,
					featuregate.CrossClusterMigrationProxy,
				}
				kv.Spec.Configuration.MigrationConfiguration = &v1.MigrationConfiguration{
					DecentralizedLiveMigrationDatapath: &datapath,
				}
			}

			createLeaseAndPod := func() {
				lease := createLease(synchronizationControllerPodName)
				_, err := clientset.CoordinationV1().Leases(kubevirtNamespace).Create(context.Background(), lease, metav1.CreateOptions{})
				Expect(err).ToNot(HaveOccurred())
				pod := &corev1.Pod{
					Name:      synchronizationControllerPodName,
					Namespace: kubevirtNamespace,
					Status: corev1.PodStatus{
						PodIPs: []corev1.PodIP{{IP: "10.244.0.1"}},
					},
				}
				_, err = clientset.CoreV1().Pods(kubevirtNamespace).Create(context.Background(), pod, metav1.CreateOptions{})
				Expect(err).ToNot(HaveOccurred())
			}

			synchronizationEndpointCondition := func(kv *v1.KubeVirt) *v1.KubeVirtCondition {
				for i := range kv.Status.Conditions {
					if kv.Status.Conditions[i].Type == v1.KubeVirtConditionSynchronizationEndpoint {
						return &kv.Status.Conditions[i]
					}
				}
				return nil
			}

			It("should advertise Route host when labeled Route exists", func() {
				enableProxyWithoutCrossCluster()
				createLeaseAndPod()
				Expect(stores.SynchronizationRouteCache.Add(&routev1.Route{
					Name:      "virt-synchronization-controller",
					Namespace: kubevirtNamespace,
					Spec: routev1.RouteSpec{
						Host: "cluster-a.example.com",
					},
					Status: routev1.RouteStatus{
						Ingress: []routev1.RouteIngress{
							{
								Host: "cluster-a.example.com",
								Conditions: []routev1.RouteIngressCondition{
									{Type: routev1.RouteAdmitted, Status: corev1.ConditionTrue},
								},
							},
						},
					},
				})).To(Succeed())

				err := reconciler.updateSynchronizationAddress()
				Expect(err).ToNot(HaveOccurred())
				Expect(kv.Status.SynchronizationAddresses).To(Equal([]string{"cluster-a.example.com:443"}))
				cond := synchronizationEndpointCondition(kv)
				Expect(cond).ToNot(BeNil())
				Expect(cond.Status).To(Equal(corev1.ConditionTrue))
				Expect(cond.Reason).To(Equal(util.ConditionReasonSynchronizationEndpointFound))
			})

			It("should advertise Ingress host when labeled Ingress exists", func() {
				enableProxyWithoutCrossCluster()
				createLeaseAndPod()
				Expect(stores.SynchronizationIngressCache.Add(&networkingv1.Ingress{
					Name:      "virt-synchronization-controller",
					Namespace: kubevirtNamespace,
					Spec: networkingv1.IngressSpec{
						Rules: []networkingv1.IngressRule{
							{Host: "cluster-b.example.com"},
						},
					},
				})).To(Succeed())

				err := reconciler.updateSynchronizationAddress()
				Expect(err).ToNot(HaveOccurred())
				Expect(kv.Status.SynchronizationAddresses).To(Equal([]string{"cluster-b.example.com:443"}))
			})

			It("should advertise Ingress LoadBalancer hostname when rules have no host", func() {
				enableProxyWithoutCrossCluster()
				createLeaseAndPod()
				Expect(stores.SynchronizationIngressCache.Add(&networkingv1.Ingress{
					Name:      "virt-synchronization-controller",
					Namespace: kubevirtNamespace,
					Spec: networkingv1.IngressSpec{
						Rules: []networkingv1.IngressRule{{}},
					},
					Status: networkingv1.IngressStatus{
						LoadBalancer: networkingv1.IngressLoadBalancerStatus{
							Ingress: []networkingv1.IngressLoadBalancerIngress{
								{Hostname: "lb.example.com"},
							},
						},
					},
				})).To(Succeed())

				err := reconciler.updateSynchronizationAddress()
				Expect(err).ToNot(HaveOccurred())
				Expect(kv.Status.SynchronizationAddresses).To(Equal([]string{"lb.example.com:443"}))
			})

			It("should advertise Service DNS name when labeled Service exists", func() {
				enableProxyWithoutCrossCluster()
				createLeaseAndPod()
				Expect(stores.SynchronizationServiceCache.Add(&corev1.Service{
					Name:      "virt-synchronization-controller",
					Namespace: kubevirtNamespace,
					Spec: corev1.ServiceSpec{
						Ports: []corev1.ServicePort{
							{Port: 9185, Protocol: corev1.ProtocolTCP},
						},
					},
				})).To(Succeed())

				err := reconciler.updateSynchronizationAddress()
				Expect(err).ToNot(HaveOccurred())
				Expect(kv.Status.SynchronizationAddresses).To(Equal([]string{"virt-synchronization-controller.kubevirt.svc:9185"}))
			})

			It("should prefer LoadBalancer hostname over Service DNS name", func() {
				enableProxyWithoutCrossCluster()
				createLeaseAndPod()
				Expect(stores.SynchronizationServiceCache.Add(&corev1.Service{
					Name:      "virt-synchronization-controller",
					Namespace: kubevirtNamespace,
					Spec: corev1.ServiceSpec{
						Type: corev1.ServiceTypeLoadBalancer,
						Ports: []corev1.ServicePort{
							{Port: 9185, Protocol: corev1.ProtocolTCP},
						},
					},
					Status: corev1.ServiceStatus{
						LoadBalancer: corev1.LoadBalancerStatus{
							Ingress: []corev1.LoadBalancerIngress{
								{Hostname: "sync-lb.example.com"},
							},
						},
					},
				})).To(Succeed())

				err := reconciler.updateSynchronizationAddress()
				Expect(err).ToNot(HaveOccurred())
				Expect(kv.Status.SynchronizationAddresses).To(Equal([]string{"sync-lb.example.com:9185"}))
			})

			It("should prefer LoadBalancer IP when hostname is empty", func() {
				enableProxyWithoutCrossCluster()
				createLeaseAndPod()
				Expect(stores.SynchronizationServiceCache.Add(&corev1.Service{
					Name:      "virt-synchronization-controller",
					Namespace: kubevirtNamespace,
					Spec: corev1.ServiceSpec{
						Type: corev1.ServiceTypeLoadBalancer,
						Ports: []corev1.ServicePort{
							{Port: 9185, Protocol: corev1.ProtocolTCP},
						},
					},
					Status: corev1.ServiceStatus{
						LoadBalancer: corev1.LoadBalancerStatus{
							Ingress: []corev1.LoadBalancerIngress{
								{IP: "203.0.113.10"},
							},
						},
					},
				})).To(Succeed())

				err := reconciler.updateSynchronizationAddress()
				Expect(err).ToNot(HaveOccurred())
				Expect(kv.Status.SynchronizationAddresses).To(Equal([]string{"203.0.113.10:9185"}))
			})

			It("should prefer the Service port named grpc when multiple ports exist", func() {
				enableProxyWithoutCrossCluster()
				createLeaseAndPod()
				Expect(stores.SynchronizationServiceCache.Add(&corev1.Service{
					Name:      "virt-synchronization-controller",
					Namespace: kubevirtNamespace,
					Spec: corev1.ServiceSpec{
						Ports: []corev1.ServicePort{
							{Name: "metrics", Port: 8443, Protocol: corev1.ProtocolTCP},
							{Name: "grpc", Port: 9185, Protocol: corev1.ProtocolTCP},
						},
					},
				})).To(Succeed())

				err := reconciler.updateSynchronizationAddress()
				Expect(err).ToNot(HaveOccurred())
				Expect(kv.Status.SynchronizationAddresses).To(Equal([]string{"virt-synchronization-controller.kubevirt.svc:9185"}))
			})

			It("should prefer Route over Ingress", func() {
				enableProxyWithoutCrossCluster()
				createLeaseAndPod()
				Expect(stores.SynchronizationRouteCache.Add(&routev1.Route{
					Name:      "virt-synchronization-controller",
					Namespace: kubevirtNamespace,
					Spec:      routev1.RouteSpec{Host: "route-host.example.com"},
					Status: routev1.RouteStatus{
						Ingress: []routev1.RouteIngress{
							{
								Host: "route-host.example.com",
								Conditions: []routev1.RouteIngressCondition{
									{Type: routev1.RouteAdmitted, Status: corev1.ConditionTrue},
								},
							},
						},
					},
				})).To(Succeed())
				Expect(stores.SynchronizationIngressCache.Add(&networkingv1.Ingress{
					Name:      "virt-synchronization-controller",
					Namespace: kubevirtNamespace,
					Spec: networkingv1.IngressSpec{
						Rules: []networkingv1.IngressRule{{Host: "ingress-host.example.com"}},
					},
				})).To(Succeed())

				err := reconciler.updateSynchronizationAddress()
				Expect(err).ToNot(HaveOccurred())
				Expect(kv.Status.SynchronizationAddresses).To(Equal([]string{"route-host.example.com:443"}))
			})

			It("should prefer Ingress over Service", func() {
				enableProxyWithoutCrossCluster()
				createLeaseAndPod()
				Expect(stores.SynchronizationIngressCache.Add(&networkingv1.Ingress{
					Name:      "virt-synchronization-controller",
					Namespace: kubevirtNamespace,
					Spec: networkingv1.IngressSpec{
						Rules: []networkingv1.IngressRule{{Host: "ingress-host.example.com"}},
					},
				})).To(Succeed())
				Expect(stores.SynchronizationServiceCache.Add(&corev1.Service{
					Name:      "virt-synchronization-controller",
					Namespace: kubevirtNamespace,
					Spec: corev1.ServiceSpec{
						Ports: []corev1.ServicePort{{Port: 9185}},
					},
				})).To(Succeed())

				err := reconciler.updateSynchronizationAddress()
				Expect(err).ToNot(HaveOccurred())
				Expect(kv.Status.SynchronizationAddresses).To(Equal([]string{"ingress-host.example.com:443"}))
			})

			DescribeTable("should report duplicate endpoints without repeating warnings when cache order changes", func(kind string, first, second any) {
				enableProxyWithoutCrossCluster()
				createLeaseAndPod()
				kv.Status.SynchronizationAddresses = []string{"stale.example.com:443"}

				store := &MockStore{list: []any{second, first}}
				switch kind {
				case "Routes":
					reconciler.stores.SynchronizationRouteCache = store
				case "Ingresses":
					reconciler.stores.SynchronizationIngressCache = store
				case "Services":
					reconciler.stores.SynchronizationServiceCache = store
				}

				Expect(reconciler.updateSynchronizationAddress()).To(Succeed())
				Expect(kv.Status.SynchronizationAddresses).To(BeNil())
				cond := synchronizationEndpointCondition(kv)
				Expect(cond).ToNot(BeNil())
				Expect(cond.Status).To(Equal(corev1.ConditionFalse))
				Expect(cond.Reason).To(Equal(util.ConditionReasonSynchronizationEndpointMisconfigured))
				message := cond.Message
				Expect(message).To(ContainSubstring("endpoint-1"))
				Expect(message).To(ContainSubstring("endpoint-2"))
				Expect(reconciler.recorder.(*record.FakeRecorder).Events).To(Receive(ContainSubstring(util.ConditionReasonSynchronizationEndpointMisconfigured)))

				By("reconciling with the same endpoints in the opposite cache order")
				store.list = []any{first, second}
				Expect(reconciler.updateSynchronizationAddress()).To(Succeed())
				Expect(kv.Status.SynchronizationAddresses).To(BeNil())
				Expect(synchronizationEndpointCondition(kv).Message).To(Equal(message))
				Expect(reconciler.recorder.(*record.FakeRecorder).Events).ToNot(Receive())
			},
				Entry("Routes", "Routes",
					&routev1.Route{Name: "endpoint-1"},
					&routev1.Route{Name: "endpoint-2"},
				),
				Entry("Ingresses", "Ingresses",
					&networkingv1.Ingress{Name: "endpoint-1"},
					&networkingv1.Ingress{Name: "endpoint-2"},
				),
				Entry("Services", "Services",
					&corev1.Service{Name: "endpoint-1"},
					&corev1.Service{Name: "endpoint-2"},
				),
			)

			It("should fall back to pod IP when no labeled endpoint exists", func() {
				enableProxyWithoutCrossCluster()
				createLeaseAndPod()

				err := reconciler.updateSynchronizationAddress()
				Expect(err).ToNot(HaveOccurred())
				Expect(kv.Status.SynchronizationAddresses).To(Equal([]string{"10.244.0.1:9185"}))
			})

			It("should ignore labeled endpoints when crossClusterNetwork is set", func() {
				datapath := v1.DecentralizedLiveMigrationDatapathProxy
				kv.Spec.Configuration.DeveloperConfiguration.FeatureGates = []string{
					featuregate.DecentralizedLiveMigration,
					featuregate.CrossClusterMigrationProxy,
				}
				kv.Spec.Configuration.MigrationConfiguration = &v1.MigrationConfiguration{
					DecentralizedLiveMigrationDatapath: &datapath,
					CrossClusterNetwork:                new("kubevirt/crosscluster-cni"),
				}
				createLeaseAndPod()
				Expect(stores.SynchronizationRouteCache.Add(&routev1.Route{
					Name:      "virt-synchronization-controller",
					Namespace: kubevirtNamespace,
					Spec:      routev1.RouteSpec{Host: "should-be-ignored.example.com"},
					Status: routev1.RouteStatus{
						Ingress: []routev1.RouteIngress{
							{
								Host: "should-be-ignored.example.com",
								Conditions: []routev1.RouteIngressCondition{
									{Type: routev1.RouteAdmitted, Status: corev1.ConditionTrue},
								},
							},
						},
					},
				})).To(Succeed())

				err := reconciler.updateSynchronizationAddress()
				Expect(err).ToNot(HaveOccurred())
				// crosscluster0 interface not present, so no addresses
				Expect(kv.Status.SynchronizationAddresses).To(BeNil())
			})

			It("should ignore labeled endpoints when proxy is disabled", func() {
				kv.Spec.Configuration.DeveloperConfiguration.FeatureGates = []string{
					featuregate.DecentralizedLiveMigration,
				}
				createLeaseAndPod()
				Expect(stores.SynchronizationRouteCache.Add(&routev1.Route{
					Name:      "virt-synchronization-controller",
					Namespace: kubevirtNamespace,
					Spec:      routev1.RouteSpec{Host: "should-be-ignored.example.com"},
					Status: routev1.RouteStatus{
						Ingress: []routev1.RouteIngress{
							{
								Host: "should-be-ignored.example.com",
								Conditions: []routev1.RouteIngressCondition{
									{Type: routev1.RouteAdmitted, Status: corev1.ConditionTrue},
								},
							},
						},
					},
				})).To(Succeed())

				err := reconciler.updateSynchronizationAddress()
				Expect(err).ToNot(HaveOccurred())
				// Direct mode uses pod IP
				Expect(kv.Status.SynchronizationAddresses).To(Equal([]string{"10.244.0.1:9185"}))
			})

			It("should use Route spec host when status ingress is empty", func() {
				enableProxyWithoutCrossCluster()
				createLeaseAndPod()
				Expect(stores.SynchronizationRouteCache.Add(&routev1.Route{
					Name:      "virt-synchronization-controller",
					Namespace: kubevirtNamespace,
					Spec:      routev1.RouteSpec{Host: "spec-host.example.com"},
				})).To(Succeed())

				err := reconciler.updateSynchronizationAddress()
				Expect(err).ToNot(HaveOccurred())
				Expect(kv.Status.SynchronizationAddresses).To(Equal([]string{"spec-host.example.com:443"}))
			})

			It("should skip Route when Admitted condition is False and fall back to pod IP", func() {
				enableProxyWithoutCrossCluster()
				createLeaseAndPod()
				Expect(stores.SynchronizationRouteCache.Add(&routev1.Route{
					Name:      "virt-synchronization-controller",
					Namespace: kubevirtNamespace,
					Spec:      routev1.RouteSpec{Host: "rejected.example.com"},
					Status: routev1.RouteStatus{
						Ingress: []routev1.RouteIngress{
							{
								Host: "rejected.example.com",
								Conditions: []routev1.RouteIngressCondition{
									{
										Type:   routev1.RouteAdmitted,
										Status: corev1.ConditionFalse,
									},
								},
							},
						},
					},
				})).To(Succeed())

				err := reconciler.updateSynchronizationAddress()
				Expect(err).ToNot(HaveOccurred())
				Expect(kv.Status.SynchronizationAddresses).To(Equal([]string{"10.244.0.1:9185"}))
			})

			It("should skip Route with Admitted=False and use Ingress instead", func() {
				enableProxyWithoutCrossCluster()
				createLeaseAndPod()
				Expect(stores.SynchronizationRouteCache.Add(&routev1.Route{
					Name:      "virt-synchronization-controller",
					Namespace: kubevirtNamespace,
					Spec:      routev1.RouteSpec{Host: "rejected.example.com"},
					Status: routev1.RouteStatus{
						Ingress: []routev1.RouteIngress{
							{
								Host: "rejected.example.com",
								Conditions: []routev1.RouteIngressCondition{
									{
										Type:   routev1.RouteAdmitted,
										Status: corev1.ConditionFalse,
									},
								},
							},
						},
					},
				})).To(Succeed())
				Expect(stores.SynchronizationIngressCache.Add(&networkingv1.Ingress{
					Name:      "virt-synchronization-controller",
					Namespace: kubevirtNamespace,
					Spec: networkingv1.IngressSpec{
						Rules: []networkingv1.IngressRule{{Host: "ingress-fallback.example.com"}},
					},
				})).To(Succeed())

				err := reconciler.updateSynchronizationAddress()
				Expect(err).ToNot(HaveOccurred())
				Expect(kv.Status.SynchronizationAddresses).To(Equal([]string{"ingress-fallback.example.com:443"}))
			})

			It("should skip Route with empty hostname and fall through to Ingress", func() {
				enableProxyWithoutCrossCluster()
				createLeaseAndPod()
				Expect(stores.SynchronizationRouteCache.Add(&routev1.Route{
					Name:      "virt-synchronization-controller",
					Namespace: kubevirtNamespace,
					Spec:      routev1.RouteSpec{},
				})).To(Succeed())
				Expect(stores.SynchronizationIngressCache.Add(&networkingv1.Ingress{
					Name:      "virt-synchronization-controller",
					Namespace: kubevirtNamespace,
					Spec: networkingv1.IngressSpec{
						Rules: []networkingv1.IngressRule{{Host: "ingress-fallback.example.com"}},
					},
				})).To(Succeed())

				err := reconciler.updateSynchronizationAddress()
				Expect(err).ToNot(HaveOccurred())
				Expect(kv.Status.SynchronizationAddresses).To(Equal([]string{"ingress-fallback.example.com:443"}))
			})

			It("should skip Ingress with empty hostname and fall through to Service", func() {
				enableProxyWithoutCrossCluster()
				createLeaseAndPod()
				Expect(stores.SynchronizationIngressCache.Add(&networkingv1.Ingress{
					Name:      "virt-synchronization-controller",
					Namespace: kubevirtNamespace,
					Spec: networkingv1.IngressSpec{
						Rules: []networkingv1.IngressRule{{Host: ""}},
					},
				})).To(Succeed())
				Expect(stores.SynchronizationServiceCache.Add(&corev1.Service{
					Name:      "virt-synchronization-controller",
					Namespace: kubevirtNamespace,
					Spec: corev1.ServiceSpec{
						Ports: []corev1.ServicePort{{Port: 9185}},
					},
				})).To(Succeed())

				err := reconciler.updateSynchronizationAddress()
				Expect(err).ToNot(HaveOccurred())
				Expect(kv.Status.SynchronizationAddresses).To(Equal([]string{"virt-synchronization-controller.kubevirt.svc:9185"}))
			})

			It("should use default synchronization port when Service has no ports", func() {
				enableProxyWithoutCrossCluster()
				createLeaseAndPod()
				Expect(stores.SynchronizationServiceCache.Add(&corev1.Service{
					Name:      "virt-synchronization-controller",
					Namespace: kubevirtNamespace,
					Spec:      corev1.ServiceSpec{},
				})).To(Succeed())

				err := reconciler.updateSynchronizationAddress()
				Expect(err).ToNot(HaveOccurred())
				Expect(kv.Status.SynchronizationAddresses).To(Equal([]string{"virt-synchronization-controller.kubevirt.svc:9185"}))
			})

			It("should use configured synchronization port when Service has no ports", func() {
				enableProxyWithoutCrossCluster()
				createLeaseAndPod()
				kv.Spec.SynchronizationPort = "7777"
				Expect(stores.SynchronizationServiceCache.Add(&corev1.Service{
					Name:      "virt-synchronization-controller",
					Namespace: kubevirtNamespace,
					Spec:      corev1.ServiceSpec{},
				})).To(Succeed())

				err := reconciler.updateSynchronizationAddress()
				Expect(err).ToNot(HaveOccurred())
				Expect(kv.Status.SynchronizationAddresses).To(Equal([]string{"virt-synchronization-controller.kubevirt.svc:7777"}))
			})

			It("should prefer the Service port over the configured sync port", func() {
				enableProxyWithoutCrossCluster()
				createLeaseAndPod()
				kv.Spec.SynchronizationPort = "7777"
				Expect(stores.SynchronizationServiceCache.Add(&corev1.Service{
					Name:      "virt-synchronization-controller",
					Namespace: kubevirtNamespace,
					Spec: corev1.ServiceSpec{
						Ports: []corev1.ServicePort{{Port: 8443}},
					},
				})).To(Succeed())

				err := reconciler.updateSynchronizationAddress()
				Expect(err).ToNot(HaveOccurred())
				Expect(kv.Status.SynchronizationAddresses).To(Equal([]string{"virt-synchronization-controller.kubevirt.svc:8443"}))
			})

			It("should clear synchronization addresses when the sync port is invalid", func() {
				enableProxyWithoutCrossCluster()
				createLeaseAndPod()
				kv.Spec.SynchronizationPort = "not-a-number"
				Expect(stores.SynchronizationServiceCache.Add(&corev1.Service{
					Name:      "virt-synchronization-controller",
					Namespace: kubevirtNamespace,
					Spec:      corev1.ServiceSpec{},
				})).To(Succeed())

				err := reconciler.updateSynchronizationAddress()
				Expect(err).ToNot(HaveOccurred())
				Expect(kv.Status.SynchronizationAddresses).To(BeNil())
				cond := synchronizationEndpointCondition(kv)
				Expect(cond).ToNot(BeNil())
				Expect(cond.Status).To(Equal(corev1.ConditionFalse))
				Expect(cond.Reason).To(Equal(util.ConditionReasonSynchronizationEndpointMisconfigured))
			})

			It("should clear synchronization addresses when the sync port is out of range", func() {
				enableProxyWithoutCrossCluster()
				createLeaseAndPod()
				kv.Spec.SynchronizationPort = "70000"
				Expect(stores.SynchronizationServiceCache.Add(&corev1.Service{
					Name:      "virt-synchronization-controller",
					Namespace: kubevirtNamespace,
					Spec:      corev1.ServiceSpec{},
				})).To(Succeed())

				err := reconciler.updateSynchronizationAddress()
				Expect(err).ToNot(HaveOccurred())
				Expect(kv.Status.SynchronizationAddresses).To(BeNil())
				cond := synchronizationEndpointCondition(kv)
				Expect(cond).ToNot(BeNil())
				Expect(cond.Status).To(Equal(corev1.ConditionFalse))
				Expect(cond.Reason).To(Equal(util.ConditionReasonSynchronizationEndpointMisconfigured))
			})
		})
	})
})
