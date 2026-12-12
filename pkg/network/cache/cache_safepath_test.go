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
 */

package cache_test

import (
	"os"
	"path/filepath"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	dutils "kubevirt.io/kubevirt/pkg/ephemeral-disk-utils"
	"kubevirt.io/kubevirt/pkg/network/cache"
	kfs "kubevirt.io/kubevirt/pkg/os/fs"
)

type safeCacheData struct {
	Key string `json:"key"`
}

// These tests cover the anchored write branch, where the cache is written into a
// root the writer does not fully trust (rootBase = /proc/<pid>/root). A symlink
// planted under that root must not redirect the write/chown outside it.
var _ = Describe("anchored (symlink-safe) cache", func() {
	const (
		relDir   = "/var/run/kubevirt-private"
		fileName = "vif-cache-eth0.json"
	)

	var (
		root        string
		outsideFile string
	)

	BeforeEach(func() {
		dutils.MockDefaultOwnershipManager()

		// root plays the role of the launcher container root (/proc/<pid>/root).
		root = GinkgoT().TempDir()
		Expect(os.MkdirAll(filepath.Join(root, "var", "run"), 0o755)).To(Succeed())

		// A file OUTSIDE the anchored root, standing in for an arbitrary host file.
		outside := GinkgoT().TempDir()
		outsideFile = filepath.Join(outside, "target")
		Expect(os.WriteFile(outsideFile, []byte("original"), 0o600)).To(Succeed())
	})

	It("writes, reads back and overwrites inside the anchored root", func() {
		c := anchoredCache(root, relDir, fileName)

		Expect(c.Write(safeCacheData{Key: "first"})).To(Succeed())

		var got safeCacheData
		Expect(c.Read(&got)).To(Equal(&safeCacheData{Key: "first"}))

		// The file must live under the anchored root, not elsewhere.
		Expect(filepath.Join(root, relDir, fileName)).To(BeAnExistingFile())

		// Overwrite must succeed (exercises the unlink-then-create path).
		Expect(c.Write(safeCacheData{Key: "second"})).To(Succeed())
		Expect(c.Read(&got)).To(Equal(&safeCacheData{Key: "second"}))
	})

	It("refuses to follow a symlink planted at the cache file and leaves the outside file untouched", func() {
		Expect(os.MkdirAll(filepath.Join(root, relDir), 0o750)).To(Succeed())
		Expect(os.Symlink(outsideFile, filepath.Join(root, relDir, fileName))).To(Succeed())

		Expect(anchoredCache(root, relDir, fileName).Write(safeCacheData{Key: "payload"})).NotTo(Succeed())
		expectFileContent(outsideFile, "original")
	})

	It("confines a symlinked directory component to the root instead of escaping outside it", func() {
		outsideDir := filepath.Dir(outsideFile)
		Expect(os.Symlink(outsideDir, filepath.Join(root, relDir))).To(Succeed())

		Expect(anchoredCache(root, relDir, fileName).Write(safeCacheData{Key: "payload"})).NotTo(Succeed())
		expectFileContent(outsideFile, "original")
		// Nothing must have been created in the real (outside-root) directory.
		Expect(filepath.Join(outsideDir, fileName)).NotTo(BeAnExistingFile())
	})

	It("does not delete an outside file through a symlinked directory component", func() {
		outsideDir := filepath.Dir(outsideFile)
		outsideCacheFile := filepath.Join(outsideDir, fileName)
		Expect(os.WriteFile(outsideCacheFile, []byte("keep"), 0o600)).To(Succeed())
		Expect(os.Symlink(outsideDir, filepath.Join(root, relDir))).To(Succeed())

		Expect(anchoredCache(root, relDir, fileName).Delete()).To(Succeed())

		// The symlinked escape must not have reached the outside file.
		Expect(outsideCacheFile).To(BeAnExistingFile())
	})
})

func anchoredCache(root, relDir, fileName string) *cache.Cache {
	GinkgoHelper()
	entry, err := cache.NewCustomCache(root, relDir, kfs.New()).Entry(fileName)
	Expect(err).NotTo(HaveOccurred())
	return &entry
}

func expectFileContent(path, want string) {
	GinkgoHelper()
	content, err := os.ReadFile(path)
	Expect(err).NotTo(HaveOccurred())
	Expect(string(content)).To(Equal(want))
}
