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

package safepath_test

import (
	"os"
	"path/filepath"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"kubevirt.io/kubevirt/pkg/safepath"
)

// These tests cover writing and removing a file under a root the caller does not
// fully trust (rootBase stands in for /proc/<pid>/root). A symlink planted anywhere
// under that root must not redirect the write or removal outside it.
var _ = Describe("no-follow file helpers", func() {
	const (
		relPath  = "/var/run/kubevirt-private/vif-cache-eth0.json"
		filePerm = 0o604
	)

	var (
		root        string
		outsideFile string
	)

	BeforeEach(func() {
		// root plays the role of the launcher container root (/proc/<pid>/root).
		root = GinkgoT().TempDir()
		Expect(os.MkdirAll(filepath.Join(root, "var", "run"), 0o755)).To(Succeed())

		// A file OUTSIDE the anchored root, standing in for an arbitrary host file.
		outside := GinkgoT().TempDir()
		outsideFile = filepath.Join(outside, "target")
		Expect(os.WriteFile(outsideFile, []byte("original"), 0o600)).To(Succeed())
	})

	It("writes, reads back and overwrites inside the anchored root", func() {
		_, err := safepath.WriteFileNoFollow(root, relPath, []byte("first"), filePerm)
		Expect(err).NotTo(HaveOccurred())

		// The file must live under the anchored root, not elsewhere.
		Expect(filepath.Join(root, relPath)).To(BeAnExistingFile())
		expectFileContent(filepath.Join(root, relPath), "first")

		// Overwrite must succeed (exercises the unlink-then-create path).
		_, err = safepath.WriteFileNoFollow(root, relPath, []byte("second"), filePerm)
		Expect(err).NotTo(HaveOccurred())
		expectFileContent(filepath.Join(root, relPath), "second")
	})

	It("refuses to follow a symlink planted at the file leaf and leaves the outside file untouched", func() {
		Expect(os.MkdirAll(filepath.Join(root, filepath.Dir(relPath)), 0o750)).To(Succeed())
		Expect(os.Symlink(outsideFile, filepath.Join(root, relPath))).To(Succeed())

		_, err := safepath.WriteFileNoFollow(root, relPath, []byte("payload"), filePerm)
		Expect(err).To(HaveOccurred())
		expectFileContent(outsideFile, "original")
	})

	It("rejects a symlinked directory component instead of traversing it", func() {
		outsideDir := filepath.Dir(outsideFile)
		Expect(os.Symlink(outsideDir, filepath.Join(root, filepath.Dir(relPath)))).To(Succeed())

		_, err := safepath.WriteFileNoFollow(root, relPath, []byte("payload"), filePerm)
		Expect(err).To(HaveOccurred())
		expectFileContent(outsideFile, "original")
		// Nothing must have been created in the real (outside-root) directory.
		Expect(filepath.Join(outsideDir, filepath.Base(relPath))).NotTo(BeAnExistingFile())
	})

	It("does not remove an outside file through a symlinked directory component", func() {
		outsideDir := filepath.Dir(outsideFile)
		outsideCacheFile := filepath.Join(outsideDir, filepath.Base(relPath))
		Expect(os.WriteFile(outsideCacheFile, []byte("keep"), 0o600)).To(Succeed())
		Expect(os.Symlink(outsideDir, filepath.Join(root, filepath.Dir(relPath)))).To(Succeed())

		// The symlinked directory component is rejected rather than traversed.
		Expect(safepath.RemoveFileNoFollow(root, relPath)).NotTo(Succeed())

		// The outside file must be untouched.
		Expect(outsideCacheFile).To(BeAnExistingFile())
	})

	It("treats a missing file or directory as a no-op on remove", func() {
		Expect(safepath.RemoveFileNoFollow(root, relPath)).To(Succeed())
	})
})

func expectFileContent(path, want string) {
	GinkgoHelper()
	content, err := os.ReadFile(path)
	Expect(err).NotTo(HaveOccurred())
	Expect(string(content)).To(Equal(want))
}
