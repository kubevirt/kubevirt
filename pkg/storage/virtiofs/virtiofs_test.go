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

package virtiofs

import (
	"os/exec"
	"path/filepath"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("virtiofsd sidecar", func() {
	It("should only start once per volume in each pod and preserve the daemon arguments", func() {
		start := func(dir, volume string) (string, error) {
			command := VirtiofsdCommand(filepath.Join(dir, volume+".sock"))
			Expect(command[len(command)-1]).To(Equal("/usr/libexec/virtiofsd"))
			command[len(command)-1] = "/bin/echo"
			args := append(command[1:], "--shared-dir=/some path", "--sandbox=none")
			out, err := exec.Command(command[0], args...).Output()
			return string(out), err
		}

		dir := GinkgoT().TempDir()
		Expect(start(dir, "data")).To(Equal("--shared-dir=/some path --sandbox=none\n"))
		out, err := start(dir, "data")
		Expect(err).To(HaveOccurred())
		Expect(out).To(BeEmpty())
		Expect(start(dir, "other")).ToNot(BeEmpty())
		Expect(start(GinkgoT().TempDir(), "data")).ToNot(BeEmpty())
	})
})
