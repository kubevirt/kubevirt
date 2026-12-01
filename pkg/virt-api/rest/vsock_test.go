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

package rest

import (
	"context"
	"crypto/tls"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"

	"github.com/emicklei/go-restful/v3"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"go.uber.org/mock/gomock"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	v1 "kubevirt.io/api/core/v1"
	"kubevirt.io/client-go/kubecli"

	kubevirtfake "kubevirt.io/client-go/kubevirt/fake"

	"kubevirt.io/kubevirt/pkg/libvmi"
	libvmistatus "kubevirt.io/kubevirt/pkg/libvmi/status"
	"kubevirt.io/kubevirt/pkg/pointer"
	"kubevirt.io/kubevirt/pkg/testutils"
)

var _ = Describe("VSOCK Subresource api", func() {
	const testVMIName = "testvmi"

	var (
		recorder   *httptest.ResponseRecorder
		request    *restful.Request
		response   *restful.Response
		virtClient *kubevirtfake.Clientset
		app        *SubresourceAPIApp

		kv = &v1.KubeVirt{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "kubevirt",
				Namespace: "kubevirt",
			},
			Spec: v1.KubeVirtSpec{
				Configuration: v1.KubeVirtConfiguration{
					DeveloperConfiguration: &v1.DeveloperConfiguration{},
				},
			},
			Status: v1.KubeVirtStatus{
				Phase: v1.KubeVirtPhaseDeploying,
			},
		}
	)

	config, _, _ := testutils.NewFakeClusterConfigUsingKV(kv)

	newVMI := func(cid *uint32) *v1.VirtualMachineInstance {
		vmi := libvmi.New(
			libvmi.WithName(testVMIName),
			libvmi.WithNamespace(metav1.NamespaceDefault),
			libvmistatus.WithStatus(libvmistatus.New(libvmistatus.WithPhase(v1.Running))),
		)
		vmi.Spec.Domain.Devices.AutoattachVSOCK = pointer.P(true)
		vmi.Status.VSOCKCID = cid
		return vmi
	}

	BeforeEach(func() {
		recorder = httptest.NewRecorder()
		request = restful.NewRequest(&http.Request{})
		response = restful.NewResponse(recorder)

		ctrl := gomock.NewController(GinkgoT())
		mockVirtClient := kubecli.NewMockKubevirtClient(ctrl)
		virtClient = kubevirtfake.NewSimpleClientset()

		mockVirtClient.EXPECT().VirtualMachineInstance(metav1.NamespaceDefault).Return(virtClient.KubevirtV1().VirtualMachineInstances(metav1.NamespaceDefault)).AnyTimes()
		mockVirtClient.EXPECT().VirtualMachineInstance("").Return(virtClient.KubevirtV1().VirtualMachineInstances("")).AnyTimes()
		mockVirtClient.EXPECT().CoreV1().Return(fake.NewSimpleClientset().CoreV1()).AnyTimes()

		app = NewSubresourceAPIApp(mockVirtClient, nil, nil, 8185, &tls.Config{InsecureSkipVerify: true}, config)
	})

	It("should reject a requested device with no CID as pending", func() {
		request.PathParameters()["name"] = testVMIName
		request.PathParameters()["namespace"] = metav1.NamespaceDefault

		_, err := virtClient.KubevirtV1().VirtualMachineInstances(metav1.NamespaceDefault).Create(context.TODO(), newVMI(nil), metav1.CreateOptions{})
		Expect(err).ToNot(HaveOccurred())

		app.VSOCKRequestHandler(request, response)

		status := ExpectStatusErrorWithCode(recorder, http.StatusConflict)
		Expect(status.ErrStatus.Message).To(ContainSubstring("VSOCK device is not attached yet"))
	})

	Describe("the VSOCK handler dialer", func() {
		pendingServer := func(statusCode int) string {
			server := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, _ *http.Request) {
				resp := restful.NewResponse(rw)
				resp.WriteError(statusCode, fmt.Errorf("VSOCK device is not attached yet"))
			}))
			DeferCleanup(server.Close)

			u, err := url.Parse(server.URL)
			Expect(err).ToNot(HaveOccurred())
			return "ws://" + u.Host + "/api/v1/namespaces/default/virtualmachineinstances/" + testVMIName + "/vsock?port=1024&tls=false"
		}

		It("should propagate the handler's pending response", func() {
			serverURL := pendingServer(http.StatusConflict)

			_, statusErr := app.vsockHandlerDialer(func(_ *v1.VirtualMachineInstance, _ kubecli.VirtHandlerConn) (string, error) {
				return serverURL, nil
			}).DialUnderlying(newVMI(pointer.P[uint32](42)))
			Expect(statusErr).To(HaveOccurred())
			Expect(statusErr.Status().Code).To(Equal(int32(http.StatusConflict)))
			Expect(statusErr.Status().Message).To(ContainSubstring("VSOCK device is not attached yet"))
		})

		It("should keep the internal error for other backend failures", func() {
			serverURL := pendingServer(http.StatusServiceUnavailable)

			_, statusErr := app.vsockHandlerDialer(func(_ *v1.VirtualMachineInstance, _ kubecli.VirtHandlerConn) (string, error) {
				return serverURL, nil
			}).DialUnderlying(newVMI(pointer.P[uint32](42)))
			Expect(statusErr).To(HaveOccurred())
			Expect(statusErr.Status().Code).To(Equal(int32(http.StatusInternalServerError)))
		})
	})
})
