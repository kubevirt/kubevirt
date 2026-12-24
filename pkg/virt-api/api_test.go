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

package virt_api

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"

	"github.com/emicklei/go-restful/v3"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/onsi/gomega/ghttp"
	"go.uber.org/mock/gomock"
	k8sv1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	authclientv1 "k8s.io/client-go/kubernetes/typed/authorization/v1"
	"k8s.io/client-go/tools/clientcmd"
	aggregatorclient "k8s.io/kube-aggregator/pkg/client/clientset_generated/clientset"
	handler3 "k8s.io/kube-openapi/pkg/handler3"
	"k8s.io/kube-openapi/pkg/spec3"

	v1 "kubevirt.io/api/core/v1"
	"kubevirt.io/client-go/kubecli"
	kubevirtfake "kubevirt.io/client-go/kubevirt/fake"

	kvtls "kubevirt.io/kubevirt/pkg/util/tls"

	"kubevirt.io/kubevirt/pkg/testutils"
	"kubevirt.io/kubevirt/pkg/virt-api/rest"
	"kubevirt.io/kubevirt/pkg/virt-operator/resource/generate/components"
)

const namespaceKubevirt = "kubevirt"

var _ = Describe("Virt-api", func() {
	var app virtAPIApp
	var server *ghttp.Server
	var backend *httptest.Server
	var ctrl *gomock.Controller
	var authorizorMock *rest.MockVirtApiAuthorizor

	BeforeEach(func() {
		app = virtAPIApp{namespace: namespaceKubevirt}
		server = ghttp.NewServer()

		backend = httptest.NewServer(nil)
		app.virtClient, _ = kubecli.GetKubevirtClientFromFlags(server.URL(), "")
		app.k8sClient, _ = kubecli.GetK8sClientFromFlags(server.URL(), "")

		config, err := clientcmd.BuildConfigFromFlags(server.URL(), "")
		Expect(err).ToNot(HaveOccurred())
		app.aggregatorClient = aggregatorclient.NewForConfigOrDie(config)

		authClient, err := authclientv1.NewForConfig(config)
		Expect(err).ToNot(HaveOccurred())
		app.authorizor = rest.NewAuthorizorFromClient(authClient.SubjectAccessReviews())

		ctrl = gomock.NewController(GinkgoT())
		authorizorMock = rest.NewMockVirtApiAuthorizor(ctrl)

		// Reset go-restful
		http.DefaultServeMux = new(http.ServeMux)
		restful.DefaultContainer = restful.NewContainer()
		restful.DefaultContainer.ServeMux = http.DefaultServeMux
	})

	Context("Virt api server", func() {

		It("should return error if extension-apiserver-authentication ConfigMap doesn't exist", func() {
			server.AppendHandlers(
				ghttp.CombineHandlers(
					ghttp.VerifyRequest("GET", "/api/v1/namespaces/kube-system/configmaps/extension-apiserver-authentication"),
					ghttp.RespondWithJSONEncoded(http.StatusNotFound, nil),
				),
			)

			err := app.readRequestHeader()
			Expect(err).To(HaveOccurred())

		})

		It("should fail without requestheader CA", func() {

			configMap := &k8sv1.ConfigMap{}
			configMap.Data = make(map[string]string)
			server.AppendHandlers(
				ghttp.CombineHandlers(
					ghttp.VerifyRequest("GET", "/api/v1/namespaces/kube-system/configmaps/extension-apiserver-authentication"),
					ghttp.RespondWithJSONEncoded(http.StatusOK, configMap),
				),
			)

			err := app.readRequestHeader()
			Expect(err).To(HaveOccurred())
		})

		It("should auto detect correct request headers from cert configmap", func() {
			configMap := &k8sv1.ConfigMap{}
			configMap.Data = make(map[string]string)
			configMap.Data[kvtls.RequestHeaderClientCAFileKey] = "morefakedata"
			configMap.Data["requestheader-username-headers"] = "[\"fakeheader1\"]"
			configMap.Data["requestheader-group-headers"] = "[\"fakeheader2\"]"
			configMap.Data["requestheader-extra-headers-prefix"] = "[\"fakeheader3-\"]"
			server.AppendHandlers(
				ghttp.CombineHandlers(
					ghttp.VerifyRequest("GET", "/api/v1/namespaces/kube-system/configmaps/extension-apiserver-authentication"),
					ghttp.RespondWithJSONEncoded(http.StatusOK, configMap),
				),
			)

			err := app.readRequestHeader()
			Expect(err).ToNot(HaveOccurred())
			Expect(app.authorizor.GetUserHeaders()).To(Equal([]string{"X-Remote-User", "fakeheader1"}))
			Expect(app.authorizor.GetGroupHeaders()).To(Equal([]string{"X-Remote-Group", "fakeheader2"}))
			Expect(app.authorizor.GetExtraPrefixHeaders()).To(Equal([]string{"X-Remote-Extra-", "fakeheader3-"}))
		})

		It("should return internal error on authorizor error", func() {
			app.authorizor = authorizorMock
			authorizorMock.EXPECT().
				Authorize(gomock.Not(gomock.Nil())).
				Return(false, "", errors.New("fake error at authorizor")).
				AnyTimes()
			app.Compose()
			resp, err := http.Get(backend.URL)
			Expect(err).ToNot(HaveOccurred())
			Expect(resp.StatusCode).To(Equal(http.StatusInternalServerError))
		})

		It("should return unauthorized error if not allowed", func() {
			app.authorizor = authorizorMock
			authorizorMock.EXPECT().
				Authorize(gomock.Not(gomock.Nil())).
				Return(false, "", nil).
				AnyTimes()
			app.Compose()
			resp, err := http.Get(backend.URL)
			Expect(err).ToNot(HaveOccurred())
			Expect(resp.StatusCode).To(Equal(http.StatusUnauthorized))
		})

		It("should return ok on root URL", func() {
			app.authorizor = authorizorMock
			authorizorMock.EXPECT().
				Authorize(gomock.Not(gomock.Nil())).
				Return(true, "", nil).
				AnyTimes()
			app.Compose()
			resp, err := http.Get(backend.URL)
			Expect(err).ToNot(HaveOccurred())
			Expect(resp.StatusCode).To(Equal(http.StatusOK))
		})

		It("should have a version endpoint", func() {
			app.authorizor = authorizorMock
			authorizorMock.EXPECT().
				Authorize(gomock.Not(gomock.Nil())).
				Return(true, "", nil).
				AnyTimes()
			app.Compose()
			resp, err := http.Get(backend.URL + "/apis/subresources.kubevirt.io/v1alpha3/version")
			Expect(err).ToNot(HaveOccurred())
			Expect(resp.StatusCode).To(Equal(http.StatusOK))
			// TODO: Check version
		})

		It("should return info on the api group version", func() {
			app.authorizor = authorizorMock
			authorizorMock.EXPECT().
				Authorize(gomock.Not(gomock.Nil())).
				Return(true, "", nil).
				AnyTimes()
			app.Compose()
			resp, err := http.Get(backend.URL + "/apis/subresources.kubevirt.io/v1alpha3/")
			Expect(err).ToNot(HaveOccurred())
			Expect(resp.StatusCode).To(Equal(http.StatusOK))
			// TODO: Check list
		})

		It("should return info on the API group", func() {
			app.authorizor = authorizorMock
			authorizorMock.EXPECT().
				Authorize(gomock.Not(gomock.Nil())).
				Return(true, "", nil).
				AnyTimes()
			app.Compose()
			resp, err := http.Get(backend.URL + "/apis/subresources.kubevirt.io/")
			Expect(err).ToNot(HaveOccurred())
			Expect(resp.StatusCode).To(Equal(http.StatusOK))
			// TODO: Check list
		})

		It("should return API group list on /apis", func() {
			app.authorizor = authorizorMock
			authorizorMock.EXPECT().
				Authorize(gomock.Not(gomock.Nil())).
				Return(true, "", nil).
				AnyTimes()
			app.Compose()
			resp, err := http.Get(backend.URL + "/apis/")
			Expect(err).ToNot(HaveOccurred())
			Expect(resp.StatusCode).To(Equal(http.StatusOK))
			// TODO: Check list
		})

		It("should return OpenAPI v3 discovery endpoint", func() {
			app.authorizor = authorizorMock
			authorizorMock.EXPECT().
				Authorize(gomock.Not(gomock.Nil())).
				Return(true, "", nil).
				AnyTimes()
			app.Compose()
			resp, err := http.Get(backend.URL + "/openapi/v3")
			Expect(err).ToNot(HaveOccurred())
			Expect(resp.StatusCode).To(Equal(http.StatusOK))
			defer resp.Body.Close()

			body, err := io.ReadAll(resp.Body)
			Expect(err).ToNot(HaveOccurred())

			var discovery handler3.OpenAPIV3Discovery
			Expect(json.Unmarshal(body, &discovery)).To(Succeed())
			Expect(discovery.Paths).ToNot(BeEmpty())
			Expect(discovery.Paths).To(HaveKey("apis/subresources.kubevirt.io/v1"))
			Expect(discovery.Paths).To(HaveKey("apis/subresources.kubevirt.io/v1alpha3"))

			hashes := make(map[string]string)
			for gvPath, pathInfo := range discovery.Paths {
				serverRelativeURL := pathInfo.ServerRelativeURL
				Expect(serverRelativeURL).ToNot(BeEmpty(), "path %s should have serverRelativeURL", gvPath)
				Expect(serverRelativeURL).To(HavePrefix("/openapi/v3/"),
					"serverRelativeURL should start with /openapi/v3/")
				Expect(serverRelativeURL).To(MatchRegexp(`\?hash=[A-F0-9]{128}$`),
					"serverRelativeURL %s should end with a valid SHA-512 hash (128 uppercase hex chars)", serverRelativeURL)

				parsedURL, err := url.Parse(serverRelativeURL)
				Expect(err).ToNot(HaveOccurred())
				hash := parsedURL.Query().Get("hash")
				hashes[gvPath] = hash
			}

			hashesSet := map[string]struct{}{}
			for _, hash := range hashes {
				Expect(hashesSet).ToNot(HaveKey(hash), "Different API versions should have different hashes since they have different specs")
				hashesSet[hash] = struct{}{}
			}
		})

		DescribeTable("should have OpenAPI v3 spec endpoint", func(version string) {
			app.authorizor = authorizorMock
			authorizorMock.EXPECT().
				Authorize(gomock.Not(gomock.Nil())).
				Return(true, "", nil).
				AnyTimes()
			app.Compose()
			resp, err := http.Get(backend.URL + "/openapi/v3/apis/subresources.kubevirt.io/" + version)
			Expect(err).ToNot(HaveOccurred())
			Expect(resp.StatusCode).To(Equal(http.StatusOK))
			defer resp.Body.Close()

			body, err := io.ReadAll(resp.Body)
			Expect(err).ToNot(HaveOccurred())

			var openAPISpec spec3.OpenAPI
			Expect(json.Unmarshal(body, &openAPISpec)).To(Succeed())
			Expect(openAPISpec.Version).To(Equal("3.0.0"))
			Expect(openAPISpec.Paths).ToNot(BeNil())
		},
			Entry("for subresources.kubevirt.io/v1", "v1"),
			Entry("for subresources.kubevirt.io/v1alpha3", "v1alpha3"),
		)
	})

	AfterEach(func() {
		backend.Close()
		server.Close()
	})
})

var _ = DescribeTable("serveLegacyPodEvictionValidation", func(status *v1.KubeVirtStatus, expectedCode int) {
	virtClient := kubecli.NewMockKubevirtClient(gomock.NewController(GinkgoT()))
	virtClient.EXPECT().GeneratedKubeVirtClient().Return(kubevirtfake.NewSimpleClientset()).AnyTimes()

	kv := &v1.KubeVirt{
		ObjectMeta: metav1.ObjectMeta{Name: "kubevirt", Namespace: "kubevirt"},
		Status:     *status,
	}
	clusterConfig, _, _ := testutils.NewFakeClusterConfigUsingKV(kv)
	app := &virtAPIApp{virtClient: virtClient, clusterConfig: clusterConfig}

	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPost, components.LegacyPodEvictionValidatePath, nil)
	app.serveLegacyPodEvictionValidation(recorder, request)

	// An empty body makes the pod eviction webhook return 400, so anything but 404
	// means the request reached it.
	Expect(recorder.Code).To(Equal(expectedCode))
},
	Entry("should return 404 when the deployment is finished",
		&v1.KubeVirtStatus{TargetDeploymentID: "new", ObservedDeploymentID: "new"}, http.StatusNotFound),
	Entry("should serve the request during an upgrade",
		&v1.KubeVirtStatus{TargetDeploymentID: "new", ObservedDeploymentID: "old"}, http.StatusBadRequest),
	Entry("should serve the request during the initial deployment",
		&v1.KubeVirtStatus{TargetDeploymentID: "new"}, http.StatusBadRequest),
)
