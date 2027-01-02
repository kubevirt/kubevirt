package tls_test

import (
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	appsv1 "k8s.io/api/apps/v1"
	k8sv1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/certificate"

	v1 "kubevirt.io/api/core/v1"

	"kubevirt.io/kubevirt/pkg/certificates/triple/cert"
	"kubevirt.io/kubevirt/pkg/testutils"
	kvtls "kubevirt.io/kubevirt/pkg/util/tls"
	virtconfig "kubevirt.io/kubevirt/pkg/virt-config"
	"kubevirt.io/kubevirt/pkg/virt-operator/resource/generate/components"
)

type mockCAManager struct {
	caBundle []byte
	cns      []string
}

type mockCertManager struct {
	crt *tls.Certificate
}

func (m *mockCertManager) Start() {
	panic("implement me")
}

func (m *mockCertManager) Stop() {
	panic("implement me")
}

func (m *mockCertManager) Current() *tls.Certificate {
	return m.crt
}

func (m *mockCertManager) ServerHealthy() bool {
	panic("implement me")
}

func (m *mockCAManager) GetCurrent() (*x509.CertPool, error) {
	pool := x509.NewCertPool()
	certs, _ := cert.ParseCertsPEM(m.caBundle)
	for _, crt := range certs {
		pool.AddCert(crt)
	}
	return pool, nil
}

func (m *mockCAManager) GetCurrentRaw() ([]byte, error) {
	return nil, fmt.Errorf("not implemented")
}

func (m *mockCAManager) GetCNs() ([]string, error) {
	return m.cns, nil
}

var _ = Describe("TLS", func() {

	var caManager kvtls.KubernetesCAManager
	var certmanagers map[string]certificate.Manager
	var clusterConfig *virtconfig.ClusterConfig
	var kubeVirtStore cache.Store

	BeforeEach(func() {
		// Bootstrap TLS for kubevirt
		certmanagers = map[string]certificate.Manager{}
		caSecrets := components.NewCACertSecrets("whatever")
		var caSecret *k8sv1.Secret
		for _, ca := range caSecrets {
			if ca.Name == components.KubeVirtCASecretName {
				caSecret = ca
			}
		}

		secrets := components.NewCertSecrets("install_namespace", "operator_namespace")
		Expect(components.PopulateSecretWithCertificate(caSecret, nil, &metav1.Duration{Duration: 1 * time.Hour})).To(Succeed())
		caCert, err := components.LoadCertificates(caSecret)
		Expect(err).ToNot(HaveOccurred())
		for _, secret := range secrets {
			Expect(components.PopulateSecretWithCertificate(secret, caCert, &metav1.Duration{Duration: 1 * time.Hour})).To(Succeed())
			crt, err := components.LoadCertificates(secret)
			certmanagers[secret.Name] = &mockCertManager{crt: crt}
			Expect(err).ToNot(HaveOccurred())
		}
		caBundle := cert.EncodeCertPEM(caCert.Leaf)
		caManager = &mockCAManager{caBundle: caBundle}

		kv := &v1.KubeVirt{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "kubevirt",
				Namespace: "kubevirt",
			},
			Spec: v1.KubeVirtSpec{
				Configuration: v1.KubeVirtConfiguration{
					DeveloperConfiguration: &v1.DeveloperConfiguration{},
				},
			},
		}
		clusterConfig, _, kubeVirtStore = testutils.NewFakeClusterConfigUsingKV(kv)
	})

	DescribeTable("on virt-handler with self-signed CA should", func(serverSecret, clientSecret string, errStr string) {
		serverTLSConfig := kvtls.SetupTLSForVirtHandlerServer(caManager, certmanagers[serverSecret], false, clusterConfig, []string{"virt-handler", "migration"})
		clientTLSConfig := kvtls.SetupTLSForVirtHandlerClients(caManager, certmanagers[clientSecret], false)
		srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprintln(w, "hello")
		}))
		srv.TLS = serverTLSConfig
		srv.StartTLS()
		defer srv.Close()
		srv.Client()
		client := &http.Client{Transport: &http.Transport{TLSClientConfig: clientTLSConfig}}
		resp, err := client.Get(srv.URL)
		if errStr == "" {
			Expect(err).ToNot(HaveOccurred())
		} else {
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring(errStr))
			return
		}
		body, err := io.ReadAll(resp.Body)
		Expect(err).ToNot(HaveOccurred())
		Expect(strings.TrimSpace(string(body))).To(Equal("hello"))
	},
		Entry(
			"connect with migration certificate",
			components.VirtHandlerServerCertSecretName,
			components.VirtHandlerMigrationClientCertSecretName,
			"",
		),
		Entry(
			"connect with proper certificates",
			components.VirtHandlerServerCertSecretName,
			components.VirtHandlerCertSecretName,
			"",
		),
		Entry(
			"fail if client uses not a client certificate",
			components.VirtHandlerServerCertSecretName,
			components.VirtHandlerServerCertSecretName,
			"remote error: tls: bad certificate",
		),
		Entry(
			"fail if server uses not a server certificate",
			components.VirtHandlerCertSecretName,
			components.VirtHandlerCertSecretName,
			"x509: certificate specifies an incompatible key usage",
		),
		Entry(
			"fail if client uses a client certificate with wrong common name",
			components.VirtHandlerServerCertSecretName,
			components.VirtSynchronizationControllerCertSecretName,
			"remote error: tls: bad certificate",
		),
		Entry(
			"fail if server uses a server certificate with wrong common name",
			components.VirtSynchronizationControllerServerCertSecretName,
			components.VirtHandlerCertSecretName,
			"common name is invalid",
		),
	)

	DescribeTable("on virt-handler with externally-managed certificates should", func(serverSecret, clientSecret string, errStr string) {
		serverTLSConfig := kvtls.SetupTLSForVirtHandlerServer(caManager, certmanagers[serverSecret], true, clusterConfig, []string{"virt-handler"})
		clientTLSConfig := kvtls.SetupTLSForVirtHandlerClients(caManager, certmanagers[clientSecret], true)
		srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprintln(w, "hello")
		}))
		srv.TLS = serverTLSConfig
		srv.StartTLS()
		defer srv.Close()
		srv.Client()
		client := &http.Client{Transport: &http.Transport{TLSClientConfig: clientTLSConfig}}
		resp, err := client.Get(srv.URL)
		if errStr == "" {
			Expect(err).ToNot(HaveOccurred())
		} else {
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring(errStr))
			return
		}
		body, err := io.ReadAll(resp.Body)
		Expect(err).ToNot(HaveOccurred())
		Expect(strings.TrimSpace(string(body))).To(Equal("hello"))
	},
		Entry(
			"connect with proper certificates",
			components.VirtHandlerServerCertSecretName,
			components.VirtHandlerCertSecretName,
			"",
		),
		Entry(
			"fail if client uses not a client certificate",
			components.VirtHandlerServerCertSecretName,
			components.VirtHandlerServerCertSecretName,
			"remote error: tls: bad certificate",
		),
		Entry(
			"fail if server uses not a server certificate",
			components.VirtHandlerCertSecretName,
			components.VirtHandlerCertSecretName,
			"x509: certificate specifies an incompatible key usage",
		),
		Entry(
			"fail if client uses a client certificate with wrong common name",
			components.VirtHandlerServerCertSecretName,
			components.VirtSynchronizationControllerCertSecretName,
			"remote error: tls: bad certificate",
		),
		Entry(
			"fail if server uses a server certificate with wrong common name",
			components.VirtSynchronizationControllerServerCertSecretName,
			components.VirtHandlerCertSecretName,
			"common name is invalid",
		),
	)

	DescribeTable("on virt-handler with intermediate-CA externally-managed certificates should", func(serverCN, clientCN, errStr string) {
		rootKey, err := cert.NewECDSAPrivateKey()
		Expect(err).ToNot(HaveOccurred())
		rootCA, err := cert.NewSelfSignedCACert(cert.Config{CommonName: "external-root-ca"}, rootKey, time.Hour)
		Expect(err).ToNot(HaveOccurred())

		interKey, err := cert.NewECDSAPrivateKey()
		Expect(err).ToNot(HaveOccurred())
		interTmpl := &x509.Certificate{
			SerialNumber:          big.NewInt(2),
			Subject:               pkix.Name{CommonName: "external-intermediate-ca"},
			NotBefore:             rootCA.NotBefore,
			NotAfter:              time.Now().Add(time.Hour).UTC(),
			KeyUsage:              x509.KeyUsageKeyEncipherment | x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
			BasicConstraintsValid: true,
			IsCA:                  true,
		}
		interDER, err := x509.CreateCertificate(rand.Reader, interTmpl, rootCA, interKey.Public(), rootKey)
		Expect(err).ToNot(HaveOccurred())
		interCA, err := x509.ParseCertificate(interDER)
		Expect(err).ToNot(HaveOccurred())

		newLeafCertManager := func(cn string, usage x509.ExtKeyUsage) certificate.Manager {
			leafKey, err := cert.NewECDSAPrivateKey()
			Expect(err).ToNot(HaveOccurred())
			leafCert, err := cert.NewSignedCert(cert.Config{
				CommonName: cn,
				Usages:     []x509.ExtKeyUsage{usage},
			}, leafKey, interCA, interKey, time.Hour)
			Expect(err).ToNot(HaveOccurred())
			return &mockCertManager{
				crt: &tls.Certificate{
					Certificate: [][]byte{leafCert.Raw, interCA.Raw},
					PrivateKey:  leafKey,
					Leaf:        leafCert,
				},
			}
		}

		externalCAManager := &mockCAManager{caBundle: cert.EncodeCertPEM(rootCA)}
		serverCertMgr := newLeafCertManager(serverCN, x509.ExtKeyUsageServerAuth)
		clientCertMgr := newLeafCertManager(clientCN, x509.ExtKeyUsageClientAuth)

		serverTLSConfig := kvtls.SetupTLSForVirtHandlerServer(externalCAManager, serverCertMgr, true, clusterConfig, []string{"virt-handler"})
		clientTLSConfig := kvtls.SetupTLSForVirtHandlerClients(externalCAManager, clientCertMgr, true)
		srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprintln(w, "hello")
		}))
		srv.TLS = serverTLSConfig
		srv.StartTLS()
		defer srv.Close()
		client := &http.Client{Transport: &http.Transport{TLSClientConfig: clientTLSConfig}}
		resp, err := client.Get(srv.URL)
		if errStr == "" {
			Expect(err).ToNot(HaveOccurred())
		} else {
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring(errStr))
			return
		}
		body, err := io.ReadAll(resp.Body)
		Expect(err).ToNot(HaveOccurred())
		Expect(strings.TrimSpace(string(body))).To(Equal("hello"))
	},
		Entry(
			"connect when intermediate-CA chain and expected common names match",
			"kubevirt.io:system:node:virt-handler",
			"kubevirt.io:system:client:virt-handler",
			"",
		),
		Entry(
			"fail when intermediate-CA client certificate has mismatched common name",
			"kubevirt.io:system:node:virt-handler",
			"kubevirt.io:system:client:other-workload",
			"remote error: tls: bad certificate",
		),
		Entry(
			"fail when intermediate-CA server certificate has mismatched common name",
			"kubevirt.io:system:node:other-workload",
			"kubevirt.io:system:client:virt-handler",
			"common name is invalid",
		),
	)

	DescribeTable("should allow anonymous TLS connections", func(setupTLS func() *tls.Config) {
		srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprintln(w, "hello")
		}))
		srv.TLS = setupTLS()
		srv.StartTLS()
		defer srv.Close()
		srv.Client()
		client := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}}
		resp, err := client.Get(srv.URL)
		Expect(err).ToNot(HaveOccurred())
		body, err := io.ReadAll(resp.Body)
		Expect(err).ToNot(HaveOccurred())
		Expect(strings.TrimSpace(string(body))).To(Equal("hello"))
	},
		Entry("to prometheus endopoints", func() *tls.Config {
			return kvtls.SetupPromTLS(certmanagers[components.VirtHandlerServerCertSecretName], clusterConfig)
		}),
		Entry("to exportproxy endpoints", func() *tls.Config {
			return kvtls.SetupExportProxyTLS(certmanagers[components.VirtHandlerServerCertSecretName], kubeVirtStore)
		}),
	)

	DescribeTable("should verify self-signed client and server certificates", func(serverSecret, clientSecret, errStr string, cns []string) {
		caManager.(*mockCAManager).cns = cns
		serverTLSConfig := kvtls.SetupTLSWithCertManager(caManager, certmanagers[serverSecret], tls.RequireAndVerifyClientCert, clusterConfig)
		clientTLSConfig := kvtls.SetupTLSForVirtHandlerClients(caManager, certmanagers[clientSecret], false)
		srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprintln(w, "hello")
		}))
		srv.TLS = serverTLSConfig
		srv.StartTLS()
		defer srv.Close()
		srv.Client()
		client := &http.Client{Transport: &http.Transport{TLSClientConfig: clientTLSConfig}}
		resp, err := client.Get(srv.URL)
		if errStr == "" {
			Expect(err).ToNot(HaveOccurred())
		} else {
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring(errStr))
			return
		}
		body, err := io.ReadAll(resp.Body)
		Expect(err).ToNot(HaveOccurred())
		Expect(strings.TrimSpace(string(body))).To(Equal("hello"))
	},
		Entry(
			"connect with proper certificates",
			components.VirtHandlerServerCertSecretName,
			components.VirtHandlerCertSecretName,
			"",
			[]string{"kubevirt.io:system:client:virt-handler"},
		),
		Entry(
			"connect with proper certificates with no CN auth",
			components.VirtHandlerServerCertSecretName,
			components.VirtHandlerCertSecretName,
			"",
			[]string{},
		),
		Entry(
			"fail if client uses an invalid certificates (CN)",
			components.VirtHandlerServerCertSecretName,
			components.VirtHandlerCertSecretName,
			"remote error: tls: bad certificate",
			[]string{"kubevirt.io:system:clientv2:virt-handler"},
		),
		Entry(
			"fail if client uses an invalid certificate",
			components.VirtHandlerServerCertSecretName,
			components.VirtHandlerServerCertSecretName,
			"remote error: tls: bad certificate",
			[]string{"kubevirt.io:system:client:virt-handler"},
		),
		Entry(
			"fail if server uses an invalid certificate",
			components.VirtHandlerCertSecretName,
			components.VirtHandlerCertSecretName,
			"x509: certificate specifies an incompatible key usage",
			[]string{"kubevirt.io:system:client:virt-handler"},
		),
	)

	DescribeTable("should verify externally-managed client and server certificates", func(serverSecret, clientSecret string, errStr string) {
		serverTLSConfig := kvtls.SetupTLSWithCertManager(caManager, certmanagers[serverSecret], tls.RequireAndVerifyClientCert, clusterConfig)
		clientTLSConfig := kvtls.SetupTLSForVirtHandlerClients(caManager, certmanagers[clientSecret], true)
		srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprintln(w, "hello")
		}))
		srv.TLS = serverTLSConfig
		srv.StartTLS()
		defer srv.Close()
		srv.Client()
		client := &http.Client{Transport: &http.Transport{TLSClientConfig: clientTLSConfig}}
		resp, err := client.Get(srv.URL)
		if errStr == "" {
			Expect(err).ToNot(HaveOccurred())
		} else {
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring(errStr))
			return
		}
		body, err := io.ReadAll(resp.Body)
		Expect(err).ToNot(HaveOccurred())
		Expect(strings.TrimSpace(string(body))).To(Equal("hello"))
	},
		Entry(
			"connect with proper certificates",
			components.VirtHandlerServerCertSecretName,
			components.VirtHandlerCertSecretName,
			"",
		),
		Entry(
			"fail if client uses an invalid certificate",
			components.VirtHandlerServerCertSecretName,
			components.VirtHandlerServerCertSecretName,
			"remote error: tls: bad certificate",
		),
		Entry(
			"fail if server uses an invalid certificate",
			components.VirtHandlerCertSecretName,
			components.VirtHandlerCertSecretName,
			"x509: certificate specifies an incompatible key usage",
		),
	)

	type configFunc func() *tls.Config

	DescribeTable("should use updated kubevirt TLSConfiguration", func(serverTLSConfigFunc, clientTLSConfigFunc configFunc) {
		serverTLSConfig := serverTLSConfigFunc()
		clientTLSConfig := clientTLSConfigFunc()
		clientTLSConfig.MaxVersion = tls.VersionTLS12
		srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprintln(w, "hello")
		}))
		srv.TLS = serverTLSConfig
		srv.StartTLS()
		defer srv.Close()
		srv.Client()
		client := &http.Client{Transport: &http.Transport{TLSClientConfig: clientTLSConfig}}
		resp, err := client.Get(srv.URL)
		Expect(err).ToNot(HaveOccurred())
		body, err := io.ReadAll(resp.Body)
		Expect(err).ToNot(HaveOccurred())
		Expect(strings.TrimSpace(string(body))).To(Equal("hello"))

		kv := clusterConfig.GetConfigFromKubeVirtCR()
		kvConfig := kv.DeepCopy()
		kvConfig.Spec.Configuration.TLSConfiguration = &v1.TLSConfiguration{
			MinTLSVersion: "VersionTLS13",
		}
		testutils.UpdateFakeKubeVirtClusterConfig(kubeVirtStore, kvConfig)
		client = &http.Client{Transport: &http.Transport{TLSClientConfig: clientTLSConfig}}
		resp, err = client.Get(srv.URL)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("remote error: tls: protocol version not supported"))
	},
		Entry("on virt-handler",
			func() *tls.Config {
				return kvtls.SetupTLSForVirtHandlerServer(caManager, certmanagers[components.VirtHandlerServerCertSecretName], false, clusterConfig, []string{"virt-handler"})
			},

			func() *tls.Config {
				return kvtls.SetupTLSForVirtHandlerClients(caManager, certmanagers[components.VirtHandlerCertSecretName], false)
			},
		),
		Entry("on prometheus endpoint",
			func() *tls.Config {
				return kvtls.SetupPromTLS(certmanagers[components.VirtHandlerServerCertSecretName], clusterConfig)
			},
			func() *tls.Config {
				return &tls.Config{InsecureSkipVerify: true}
			},
		),
		Entry("on exportproxy endpoint",
			func() *tls.Config {
				return kvtls.SetupExportProxyTLS(certmanagers[components.VirtHandlerServerCertSecretName], kubeVirtStore)
			},
			func() *tls.Config {
				return &tls.Config{InsecureSkipVerify: true}
			},
		),
	)

	Describe("InjectTLSConfigIntoDeployment", func() {
		const (
			containerName          = "test-container"
			existingArg            = "--existing-arg"
			existingArgValue       = "value"
			tlsCipherSuitesArg     = "--tls-cipher-suites"
			tlsMinVersionArg       = "--tls-min-version"
			tlsCurvePreferencesArg = "--tls-curve-preferences"
		)

		var deployment *appsv1.Deployment

		BeforeEach(func() {
			deployment = &appsv1.Deployment{
				Spec: appsv1.DeploymentSpec{
					Template: k8sv1.PodTemplateSpec{
						Spec: k8sv1.PodSpec{
							Containers: []k8sv1.Container{
								{
									Name: containerName,
									Args: []string{existingArg, existingArgValue},
								},
							},
						},
					},
				},
			}
		})

		It("should inject default TLS min version when KubeVirt has no TLS config", func() {
			kv := &v1.KubeVirt{}
			Expect(kvtls.InjectTLSConfigIntoDeployment(kv, deployment, containerName)).To(Succeed())

			args := deployment.Spec.Template.Spec.Containers[0].Args
			Expect(args).To(ContainElements(existingArg, existingArgValue))
			Expect(args).To(ContainElements(tlsMinVersionArg, string(v1.VersionTLS12)))
			Expect(args).NotTo(ContainElement(tlsCipherSuitesArg))
		})

		It("should inject custom TLS configuration from KubeVirt", func() {
			kv := &v1.KubeVirt{
				Spec: v1.KubeVirtSpec{
					Configuration: v1.KubeVirtConfiguration{
						TLSConfiguration: &v1.TLSConfiguration{
							MinTLSVersion: v1.VersionTLS13,
							Ciphers:       []string{"TLS_AES_128_GCM_SHA256", "TLS_AES_256_GCM_SHA384"},
						},
					},
				},
			}
			Expect(kvtls.InjectTLSConfigIntoDeployment(kv, deployment, containerName)).To(Succeed())

			args := deployment.Spec.Template.Spec.Containers[0].Args
			Expect(args).To(ContainElements(existingArg, existingArgValue))
			Expect(args).To(ContainElements(tlsCipherSuitesArg, "TLS_AES_128_GCM_SHA256,TLS_AES_256_GCM_SHA384"))
			Expect(args).To(ContainElements(tlsMinVersionArg, string(v1.VersionTLS13)))
		})

		It("should only inject min version when ciphers are empty", func() {
			kv := &v1.KubeVirt{
				Spec: v1.KubeVirtSpec{
					Configuration: v1.KubeVirtConfiguration{
						TLSConfiguration: &v1.TLSConfiguration{
							MinTLSVersion: v1.VersionTLS13,
							Ciphers:       []string{},
						},
					},
				},
			}
			Expect(kvtls.InjectTLSConfigIntoDeployment(kv, deployment, containerName)).To(Succeed())

			args := deployment.Spec.Template.Spec.Containers[0].Args
			Expect(args).To(ContainElements(tlsMinVersionArg, string(v1.VersionTLS13)))
			Expect(args).NotTo(ContainElement(tlsCipherSuitesArg))
		})

		It("should work with nil KubeVirt and inject default min version", func() {
			Expect(kvtls.InjectTLSConfigIntoDeployment(nil, deployment, containerName)).To(Succeed())

			args := deployment.Spec.Template.Spec.Containers[0].Args
			Expect(args).To(ContainElements(tlsMinVersionArg, string(v1.VersionTLS12)))
			Expect(args).NotTo(ContainElement(tlsCipherSuitesArg))
		})

		It("should inject curve preferences when feature gate is enabled and groups are configured", func() {
			kv := &v1.KubeVirt{
				Spec: v1.KubeVirtSpec{
					Configuration: v1.KubeVirtConfiguration{
						DeveloperConfiguration: &v1.DeveloperConfiguration{
							FeatureGates: []string{"TLSGroupPreferences"},
						},
						TLSConfiguration: &v1.TLSConfiguration{
							MinTLSVersion: v1.VersionTLS13,
							Groups:        []string{"secp384r1", "X25519"},
						},
					},
				},
			}
			expectedDeployment := deployment.DeepCopy()
			expectedDeployment.Spec.Template.Spec.Containers[0].Args = []string{
				existingArg, existingArgValue,
				tlsMinVersionArg, string(v1.VersionTLS13),
				tlsCurvePreferencesArg, fmt.Sprintf("%d,%d", tls.CurveP384, tls.X25519),
			}
			Expect(kvtls.InjectTLSConfigIntoDeployment(kv, deployment, containerName)).To(Succeed())
			Expect(deployment).To(Equal(expectedDeployment))
		})

		It("should not inject curve preferences when feature gate is disabled", func() {
			kv := &v1.KubeVirt{
				Spec: v1.KubeVirtSpec{
					Configuration: v1.KubeVirtConfiguration{
						TLSConfiguration: &v1.TLSConfiguration{
							Groups: []string{"secp384r1", "X25519"},
						},
					},
				},
			}
			expectedDeployment := deployment.DeepCopy()
			expectedDeployment.Spec.Template.Spec.Containers[0].Args = []string{
				existingArg, existingArgValue,
			}
			Expect(kvtls.InjectTLSConfigIntoDeployment(kv, deployment, containerName)).To(Succeed())
			Expect(deployment).To(Equal(expectedDeployment))
		})

		It("should not inject curve preferences when groups are empty", func() {
			kv := &v1.KubeVirt{
				Spec: v1.KubeVirtSpec{
					Configuration: v1.KubeVirtConfiguration{
						DeveloperConfiguration: &v1.DeveloperConfiguration{
							FeatureGates: []string{"TLSGroupPreferences"},
						},
						TLSConfiguration: &v1.TLSConfiguration{
							Groups: []string{},
						},
					},
				},
			}
			expectedDeployment := deployment.DeepCopy()
			expectedDeployment.Spec.Template.Spec.Containers[0].Args = []string{
				existingArg, existingArgValue,
			}
			Expect(kvtls.InjectTLSConfigIntoDeployment(kv, deployment, containerName)).To(Succeed())
			Expect(deployment).To(Equal(expectedDeployment))
		})

		It("should not inject curve preferences when KubeVirt is nil", func() {
			expectedDeployment := deployment.DeepCopy()
			expectedDeployment.Spec.Template.Spec.Containers[0].Args = []string{
				existingArg, existingArgValue,
				tlsMinVersionArg, string(v1.VersionTLS12),
			}
			Expect(kvtls.InjectTLSConfigIntoDeployment(nil, deployment, containerName)).To(Succeed())
			Expect(deployment).To(Equal(expectedDeployment))
		})

		It("should return error when container is not found", func() {
			Expect(kvtls.InjectTLSConfigIntoDeployment(&v1.KubeVirt{}, deployment, "nonexistent")).
				To(MatchError(ContainSubstring("not found in deployment")))
		})
	})

	Describe("ApplyTLSConfigurationFromKubeVirtStore", func() {
		It("should apply default TLS 1.2 when KubeVirt has no TLS config", func() {
			config := &tls.Config{}
			kvtls.ApplyTLSConfigurationFromKubeVirtStore(config, kubeVirtStore)

			Expect(config.MinVersion).To(Equal(uint16(tls.VersionTLS12)))
			Expect(config.CipherSuites).To(BeNil())
			Expect(config.CurvePreferences).To(BeNil())
		})

		It("should apply custom TLS configuration from KubeVirt", func() {
			kv := testutils.GetFakeKubeVirtClusterConfig(kubeVirtStore)
			kvConfig := kv.DeepCopy()
			kvConfig.Spec.Configuration.TLSConfiguration = &v1.TLSConfiguration{
				MinTLSVersion: v1.VersionTLS13,
				Ciphers:       []string{"TLS_AES_128_GCM_SHA256", "TLS_AES_256_GCM_SHA384"},
			}
			testutils.UpdateFakeKubeVirtClusterConfig(kubeVirtStore, kvConfig)

			config := &tls.Config{}
			kvtls.ApplyTLSConfigurationFromKubeVirtStore(config, kubeVirtStore)

			Expect(config.MinVersion).To(Equal(uint16(tls.VersionTLS13)))
			Expect(config.CipherSuites).To(Equal(kvtls.CipherSuiteIds([]string{"TLS_AES_128_GCM_SHA256", "TLS_AES_256_GCM_SHA384"})))
		})

		It("should never set CurvePreferences even when groups are configured and feature gate is enabled", func() {
			kv := testutils.GetFakeKubeVirtClusterConfig(kubeVirtStore)
			kvConfig := kv.DeepCopy()
			kvConfig.Spec.Configuration.DeveloperConfiguration = &v1.DeveloperConfiguration{
				FeatureGates: []string{"TLSGroupPreferences"},
			}
			kvConfig.Spec.Configuration.TLSConfiguration = &v1.TLSConfiguration{
				MinTLSVersion: v1.VersionTLS12,
				Groups:        []string{"X25519", "secp256r1"},
			}
			testutils.UpdateFakeKubeVirtClusterConfig(kubeVirtStore, kvConfig)

			config := &tls.Config{}
			kvtls.ApplyTLSConfigurationFromKubeVirtStore(config, kubeVirtStore)

			Expect(config.CurvePreferences).To(BeNil(),
				"CurvePreferences must stay unset on client paths so that export-proxy "+
					"clients can still connect to export-server pods created with different groups")
		})
	})

	DescribeTable("CurvePreferenceIds", func(input []string, expected []tls.CurveID) {
		Expect(kvtls.CurvePreferenceIds(input)).To(Equal(expected))
	},
		Entry("should return nil for nil input", nil, nil),
		Entry("should return nil for empty input", []string{}, nil),
		Entry("should map all recognised group names in sorted order",
			[]string{"X25519", "secp256r1", "secp384r1", "secp521r1", "X25519MLKEM768", "SecP256r1MLKEM768", "SecP384r1MLKEM1024"},
			[]tls.CurveID{tls.CurveP256, tls.CurveP384, tls.CurveP521, tls.X25519, tls.SecP256r1MLKEM768, tls.X25519MLKEM768, tls.SecP384r1MLKEM1024},
		),
		Entry("should skip unrecognised group names",
			[]string{"X25519", "unknownGroup", "secp256r1"},
			[]tls.CurveID{tls.CurveP256, tls.X25519},
		),
		Entry("should return nil when all names are unrecognised",
			[]string{"foo", "bar"}, nil,
		),
		Entry("should deduplicate and return sorted order",
			[]string{"X25519", "secp256r1", "X25519", "secp384r1", "secp256r1"},
			[]tls.CurveID{tls.CurveP256, tls.CurveP384, tls.X25519},
		),
	)

})
