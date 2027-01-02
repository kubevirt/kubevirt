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

package profiler

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"

	restful "github.com/emicklei/go-restful/v3"
	"github.com/google/pprof/profile"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	v1 "kubevirt.io/api/core/v1"

	"kubevirt.io/kubevirt/pkg/testutils"
)

var _ = BeforeSuite(func() {
})

var _ = Describe("profiler manager http handler callbacks", func() {
	It("should deny request when ClusterProfiler is not enabled", func() {
		clusterConfig, _, _ := testutils.NewFakeClusterConfigUsingKVConfig(&v1.KubeVirtConfiguration{
			DeveloperConfiguration: &v1.DeveloperConfiguration{
				ClusterProfiler: false,
			},
		})

		manager := &ProfileManager{
			clusterConfig: clusterConfig,
		}

		recorder := httptest.NewRecorder()
		response := restful.NewResponse(recorder)
		manager.HandleStartProfiler(nil, response)
		Expect(response.StatusCode()).To(Equal(http.StatusForbidden))

		recorder = httptest.NewRecorder()
		response = restful.NewResponse(recorder)
		manager.HandleStopProfiler(nil, response)
		Expect(response.StatusCode()).To(Equal(http.StatusForbidden))

		recorder = httptest.NewRecorder()
		response = restful.NewResponse(recorder)
		manager.HandleDumpProfiler(nil, response)
		Expect(response.StatusCode()).To(Equal(http.StatusForbidden))
	})

	It("should return gzip-compressed protobuf pprof data when ClusterProfiler is enabled", func() {
		clusterConfig, _, _ := testutils.NewFakeClusterConfigUsingKVConfig(&v1.KubeVirtConfiguration{
			DeveloperConfiguration: &v1.DeveloperConfiguration{
				ClusterProfiler: true,
			},
		})

		manager := NewProfileManager(clusterConfig)

		recorder := httptest.NewRecorder()
		response := restful.NewResponse(recorder)
		manager.HandleDumpProfiler(nil, response)
		Expect(response.StatusCode()).To(Equal(http.StatusOK))

		var result v1.ProfilerResult
		Expect(json.Unmarshal(recorder.Body.Bytes(), &result)).To(Succeed())
		Expect(result.PprofData).ToNot(BeEmpty())

		// The cpu profile is only served after a profiling run was started
		// and stopped; this spec never starts one.
		Expect(result.PprofData).ToNot(HaveKey("cpu.pprof"))
		for profileType, data := range result.PprofData {
			Expect(len(data)).To(BeNumerically(">=", 2), "%s.pprof should contain data", profileType)
			Expect(data[:2]).To(Equal([]byte{0x1f, 0x8b}), "%s.pprof should be gzip-compressed protobuf", profileType)
			parsed, err := profile.Parse(bytes.NewReader(data))
			Expect(err).ToNot(HaveOccurred(), "%s.pprof should parse with the pprof protobuf parser", profileType)
			Expect(parsed).ToNot(BeNil())
		}
	})

})
