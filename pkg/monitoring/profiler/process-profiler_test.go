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
	"path/filepath"

	"github.com/google/pprof/profile"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("process profiler", func() {
	var (
		profilerUnderTest      *pprofData
		originalBaseDir        string
		originalCPUProfilePath string
	)

	BeforeEach(func() {
		// The profile file paths are package-level state pointing at
		// "/profile-data", which is not writable in unit tests. Redirect them
		// to a per-test directory and restore them afterwards so this spec
		// stays isolated from the rest of the suite.
		originalBaseDir = ProcessProfileBaseDir
		originalCPUProfilePath = cpuProfileFilePath
		ProcessProfileBaseDir = GinkgoT().TempDir()
		cpuProfileFilePath = filepath.Join(ProcessProfileBaseDir, "cpu.pprof")
		profilerUnderTest = &pprofData{}
	})

	AfterEach(func() {
		// Stop any running CPU profiling and drop results so process-global
		// profiler state does not leak into other specs.
		profilerUnderTest.stopProcessProfiler(true)
		ProcessProfileBaseDir = originalBaseDir
		cpuProfileFilePath = originalCPUProfilePath
	})

	It("should dump all profile types as gzip-compressed protobuf parseable by the pprof tooling", func() {
		Expect(profilerUnderTest.startProcessProfiler()).To(Succeed())
		profilerUnderTest.stopProcessProfiler(false)

		results, err := profilerUnderTest.dumpProcessProfilerResults()
		Expect(err).ToNot(HaveOccurred())

		expectedTypes := []string{"heap", "goroutine", "allocs", "threadcreate", "block", "mutex", "cpu"}
		Expect(results).To(HaveLen(len(expectedTypes)))
		for _, profileType := range expectedTypes {
			data, ok := results[profileType+".pprof"]
			Expect(ok).To(BeTrue(), "expected %s.pprof to be dumped", profileType)
			expectGzipEncodedProtobuf(data, profileType)
		}
	})

	It("should omit the cpu profile when profiling was never started", func() {
		results, err := profilerUnderTest.dumpProcessProfilerResults()
		Expect(err).ToNot(HaveOccurred())

		Expect(results).ToNot(HaveKey("cpu.pprof"))
		data, ok := results["heap.pprof"]
		Expect(ok).To(BeTrue(), "expected heap.pprof to be dumped without a started profiler")
		expectGzipEncodedProtobuf(data, "heap")
	})
})

// expectGzipEncodedProtobuf asserts that data holds a pprof payload in the
// gzip-compressed protobuf wire format, which "go tool pprof" consumes
// natively. It deliberately does not assert sample counts: profiles like
// block or mutex are legitimately empty unless their rate was enabled.
func expectGzipEncodedProtobuf(data []byte, profileType string) {
	Expect(len(data)).To(BeNumerically(">=", 2), "%s.pprof should contain data", profileType)
	Expect(data[:2]).To(Equal([]byte{0x1f, 0x8b}), "%s.pprof should be gzip-compressed protobuf", profileType)
	parsed, err := profile.Parse(bytes.NewReader(data))
	Expect(err).ToNot(HaveOccurred(), "%s.pprof should parse with the pprof protobuf parser", profileType)
	Expect(parsed).ToNot(BeNil())
}
