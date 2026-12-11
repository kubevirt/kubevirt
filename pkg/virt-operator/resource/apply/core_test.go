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
	"encoding/json"
	"time"

	jsonpatch "gopkg.in/evanphx/json-patch.v4"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/testing"
	"k8s.io/client-go/util/workqueue"

	"go.uber.org/mock/gomock"
	"k8s.io/client-go/tools/cache"

	"kubevirt.io/client-go/kubecli"

	"kubevirt.io/kubevirt/pkg/certificates/triple"
	"kubevirt.io/kubevirt/pkg/certificates/triple/cert"
	"kubevirt.io/kubevirt/pkg/controller"
	"kubevirt.io/kubevirt/pkg/pointer"
	"kubevirt.io/kubevirt/pkg/virt-config/featuregate"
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
				ObjectMeta: metav1.ObjectMeta{
					Name:      "kubevirt",
					Namespace: operatorNamespace,
				},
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
				ObjectMeta: metav1.ObjectMeta{
					Name:      components.ExternalKubeVirtCAConfigMapName,
					Namespace: kv.Namespace,
				},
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

	Context("should reconcile service account", func() {

		newServiceAccount := func() *corev1.ServiceAccount {
			return &corev1.ServiceAccount{
				TypeMeta: metav1.TypeMeta{
					APIVersion: "v1",
					Kind:       "ServiceAccount",
				},
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "namespace",
					Name:      "name",
				},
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
					ObjectMeta: metav1.ObjectMeta{
						Annotations: map[string]string{
							v1.InstallStrategyVersionAnnotation:    config.GetKubeVirtVersion(),
							v1.InstallStrategyRegistryAnnotation:   config.GetImageRegistry(),
							v1.InstallStrategyIdentifierAnnotation: config.GetDeploymentID(),
							v1.KubeVirtGenerationAnnotation:        "1",
						},
						Labels: map[string]string{
							v1.ManagedByLabel: v1.ManagedByLabelOperatorValue,
						},
					},
					Spec: corev1.ServiceSpec{
						ClusterIP: "2.2.2.2",
						Type:      corev1.ServiceTypeClusterIP,
					},
				},
				&corev1.Service{
					ObjectMeta: metav1.ObjectMeta{
						Annotations: map[string]string{
							v1.InstallStrategyVersionAnnotation:    config.GetKubeVirtVersion(),
							v1.InstallStrategyRegistryAnnotation:   config.GetImageRegistry(),
							v1.InstallStrategyIdentifierAnnotation: config.GetDeploymentID(),
							v1.KubeVirtGenerationAnnotation:        "1",
						},
						Labels: map[string]string{
							v1.ManagedByLabel: v1.ManagedByLabelOperatorValue,
						},
					},
					Spec: corev1.ServiceSpec{
						Type: corev1.ServiceTypeClusterIP,
					},
				},
				false, false),
			Entry("should update labels, annotations on update",
				&corev1.Service{
					ObjectMeta: metav1.ObjectMeta{
						Annotations: map[string]string{
							v1.InstallStrategyVersionAnnotation:    "oldversion",
							v1.InstallStrategyRegistryAnnotation:   "oldversion",
							v1.InstallStrategyIdentifierAnnotation: config.GetDeploymentID(),
						},
						Labels: map[string]string{
							v1.ManagedByLabel: v1.ManagedByLabelOperatorValue,
						},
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
					ObjectMeta: metav1.ObjectMeta{
						Annotations: map[string]string{
							v1.InstallStrategyVersionAnnotation:    config.GetKubeVirtVersion(),
							v1.InstallStrategyRegistryAnnotation:   config.GetImageRegistry(),
							v1.InstallStrategyIdentifierAnnotation: config.GetDeploymentID(),
						},
						Labels: map[string]string{
							v1.ManagedByLabel: v1.ManagedByLabelOperatorValue,
						},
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
					ObjectMeta: metav1.ObjectMeta{
						Annotations: map[string]string{
							v1.InstallStrategyVersionAnnotation:    config.GetKubeVirtVersion(),
							v1.InstallStrategyRegistryAnnotation:   config.GetImageRegistry(),
							v1.InstallStrategyIdentifierAnnotation: config.GetDeploymentID(),
							v1.KubeVirtGenerationAnnotation:        "1",
						},
						Labels: map[string]string{
							v1.ManagedByLabel: v1.ManagedByLabelOperatorValue,
						},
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
					ObjectMeta: metav1.ObjectMeta{
						Annotations: map[string]string{
							v1.InstallStrategyVersionAnnotation:    config.GetKubeVirtVersion(),
							v1.InstallStrategyRegistryAnnotation:   config.GetImageRegistry(),
							v1.InstallStrategyIdentifierAnnotation: config.GetDeploymentID(),
							v1.KubeVirtGenerationAnnotation:        "1",
						},
						Labels: map[string]string{
							v1.ManagedByLabel: v1.ManagedByLabelOperatorValue,
						},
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
					ObjectMeta: metav1.ObjectMeta{
						Annotations: map[string]string{
							v1.InstallStrategyVersionAnnotation:    "old",
							v1.InstallStrategyRegistryAnnotation:   "old",
							v1.InstallStrategyIdentifierAnnotation: "old",
						},
						Labels: map[string]string{
							v1.ManagedByLabel: v1.ManagedByLabelOperatorValue,
						},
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
					ObjectMeta: metav1.ObjectMeta{
						Annotations: map[string]string{
							v1.InstallStrategyVersionAnnotation:    config.GetKubeVirtVersion(),
							v1.InstallStrategyRegistryAnnotation:   config.GetImageRegistry(),
							v1.InstallStrategyIdentifierAnnotation: config.GetDeploymentID(),
						},
						Labels: map[string]string{
							v1.ManagedByLabel: v1.ManagedByLabelOperatorValue,
						},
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
					ObjectMeta: metav1.ObjectMeta{
						Annotations: map[string]string{
							v1.KubeVirtGenerationAnnotation: "1",
						},
					},
					Spec: corev1.ServiceSpec{
						Type: corev1.ServiceTypeClusterIP,
					},
				},
				&corev1.Service{
					ObjectMeta: metav1.ObjectMeta{
						Annotations: map[string]string{
							v1.KubeVirtGenerationAnnotation: "1",
						},
					},
					Spec: corev1.ServiceSpec{
						Type: corev1.ServiceTypeNodePort,
					},
				}),
			Entry("should delete and recreate service if not of type ClusterIP.",
				&corev1.Service{
					ObjectMeta: metav1.ObjectMeta{
						Annotations: map[string]string{
							v1.KubeVirtGenerationAnnotation: "1",
						},
					},
					Spec: corev1.ServiceSpec{
						Type: corev1.ServiceTypeNodePort,
					},
				},
				&corev1.Service{
					ObjectMeta: metav1.ObjectMeta{
						Annotations: map[string]string{
							v1.KubeVirtGenerationAnnotation: "1",
						},
					},
					Spec: corev1.ServiceSpec{
						Type: corev1.ServiceTypeNodePort,
					},
				}),
			Entry("should delete and recreate service if ClusterIP changes (clusterIP is not mutable)",
				&corev1.Service{
					ObjectMeta: metav1.ObjectMeta{
						Annotations: map[string]string{
							v1.KubeVirtGenerationAnnotation: "1",
						},
					},
					Spec: corev1.ServiceSpec{
						ClusterIP: "2.2.2.2",
						Type:      corev1.ServiceTypeClusterIP,
					},
				},
				&corev1.Service{
					ObjectMeta: metav1.ObjectMeta{
						Annotations: map[string]string{
							v1.KubeVirtGenerationAnnotation: "1",
						},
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

			expectations := &util.Expectations{}
			kv = &v1.KubeVirt{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "kubevirt",
					Namespace: "kubevirt",
				},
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
			}
		})
		createLease := func(holder string) *coordinationv1.Lease {
			return &coordinationv1.Lease{
				ObjectMeta: metav1.ObjectMeta{
					Name:      components.VirtSynchronizationControllerName,
					Namespace: kubevirtNamespace,
				},
				Spec: coordinationv1.LeaseSpec{
					HolderIdentity: pointer.P(holder),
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
				ObjectMeta: metav1.ObjectMeta{
					Name:              synchronizationControllerPodName,
					Namespace:         kubevirtNamespace,
					DeletionTimestamp: pointer.P(metav1.Now()),
				},
				Status: corev1.PodStatus{
					PodIPs: []corev1.PodIP{
						{
							IP: "1.1.1.1",
						},
					},
				},
			}, "", ""),
			Entry("if pod found without migration network, without ip address", &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      synchronizationControllerPodName,
					Namespace: kubevirtNamespace,
				},
				Status: corev1.PodStatus{},
			}, "", ""),
			Entry("if pod found without migration network, but with ip address", &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      synchronizationControllerPodName,
					Namespace: kubevirtNamespace,
				},
				Status: corev1.PodStatus{
					PodIPs: []corev1.PodIP{
						{
							IP: "1.1.1.1",
						},
					},
				},
			}, "", "1.1.1.1:9185"),
			Entry("if pod found with migration network, use the migration ip address", &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      synchronizationControllerPodName,
					Namespace: kubevirtNamespace,
					Annotations: map[string]string{
						networkv1.NetworkAttachmentAnnot: networkAnnotationValue,
						networkv1.NetworkStatusAnnot:     networkStatusAnnotationValue,
					},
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
				ObjectMeta: metav1.ObjectMeta{
					Name:      synchronizationControllerPodName,
					Namespace: kubevirtNamespace,
					Annotations: map[string]string{
						networkv1.NetworkAttachmentAnnot: networkAnnotationValue,
						networkv1.NetworkStatusAnnot:     networkStatusAnnotationValue,
					},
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
				ObjectMeta: metav1.ObjectMeta{
					Name:      synchronizationControllerPodName,
					Namespace: kubevirtNamespace,
				},
				Status: corev1.PodStatus{
					PodIPs: []corev1.PodIP{
						{
							IP: "fd02:0:0:1::cb",
						},
					},
				},
			}, "", "[fd02:0:0:1::cb]:9185"),
		)
	})
})
