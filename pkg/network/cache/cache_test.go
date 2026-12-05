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
)

var _ = Describe("cache", func() {
	var cacheCreator tempCacheCreator
	var cache *cache.Cache

	type data struct {
		Key   string `json:"key"`
		Value string `json:"value"`
	}
	var testData data

	BeforeEach(func() {
		cache = cacheCreator.New("/this/is/a/test/cache")
		Expect(cache).NotTo(BeNil())
		dutils.MockDefaultOwnershipManager()

		testData = data{
			Key:   "mykey",
			Value: "myvalue",
		}
	})

	AfterEach(func() { Expect(cache.Delete()).To(Succeed()) })

	It("should return os.ErrNotExist if no cache entry exists", func() {
		var newData data
		_, err := cache.Read(&newData)
		Expect(err).To(MatchError(os.ErrNotExist))
	})

	It("should save and restore data", func() {
		Expect(cache.Write(testData)).To(Succeed())

		var newData data
		Expect(cache.Read(&newData)).To(Equal(&testData))
	})

	It("should remove the cache file", func() {
		Expect(cache.Write(testData)).To(Succeed())

		var newData data
		_, err := cache.Read(&newData)
		Expect(err).NotTo(HaveOccurred())

		Expect(cache.Delete()).To(Succeed())

		_, err = cache.Read(&newData)
		Expect(err).To(MatchError(os.ErrNotExist))
	})

	It("should save, restore and remove a cache entry (sub-cache)", func() {
		const subcacheName = "subcache"
		subCache, err := cache.Entry(subcacheName)
		Expect(err).NotTo(HaveOccurred())

		var newData data
		_, err = subCache.Read(&newData)
		Expect(err).To(MatchError(os.ErrNotExist))

		Expect(subCache.Write(testData)).To(Succeed())
		Expect(subCache.Read(&newData)).To(Equal(&testData))

		Expect(subCache.Delete()).To(Succeed())
		_, err = subCache.Read(&newData)
		Expect(err).To(MatchError(os.ErrNotExist))
	})

	It("should not create an entry to a cache that has an existing backend store (e.g. data file)", func() {
		Expect(cache.Write(testData)).To(Succeed())

		const subcacheName = "subcache"
		_, err := cache.Entry(subcacheName)
		Expect(err).To(MatchError("unable to define entry: parent cache has an existing store"))
	})

	It("should not be able to write to a cache that has child entries", func() {
		const subcacheName = "subcache"
		subCache, err := cache.Entry(subcacheName)
		Expect(err).NotTo(HaveOccurred())
		Expect(subCache.Write(testData)).To(Succeed())

		err = cache.Write(testData)
		Expect(err).NotTo(Succeed())
		Expect(err.Error()).To(HaveSuffix("is a directory"))
	})
})

var _ = Describe("DHCP interface cache on an untrusted pod filesystem", func() {
	const (
		pid       = "123"
		ifaceName = "eth0"
		unchanged = "unchanged"
	)

	var (
		cacheCreator tempCacheCreator
		podRoot      string
		cacheDir     string
		cacheFile    string
		outsideDir   string
		dhcpConfig   *cache.DHCPConfig
	)

	BeforeEach(func() {
		dutils.MockDefaultOwnershipManager()
		Expect(cacheCreator.New("")).NotTo(BeNil())

		podRoot = filepath.Join(cacheCreator.tmpDir, "proc", pid, "root")
		// The root filesystem of a running virt-launcher always exists.
		Expect(os.MkdirAll(podRoot, 0o750)).To(Succeed())
		cacheDir = filepath.Join(podRoot, "var", "run", "kubevirt-private")
		cacheFile = filepath.Join(cacheDir, "vif-cache-"+ifaceName+".json")
		outsideDir = filepath.Join(cacheCreator.tmpDir, "outside")
		Expect(os.MkdirAll(outsideDir, 0o750)).To(Succeed())

		dhcpConfig = &cache.DHCPConfig{Name: ifaceName, Mtu: 1500}
	})

	AfterEach(func() { Expect(cacheCreator.New("").Delete()).To(Succeed()) })

	It("should save and restore the config, replacing an existing one", func() {
		Expect(cache.WriteDHCPInterfaceCache(&cacheCreator, pid, ifaceName, &cache.DHCPConfig{Name: "old"})).To(Succeed())
		Expect(cache.WriteDHCPInterfaceCache(&cacheCreator, pid, ifaceName, dhcpConfig)).To(Succeed())

		Expect(cache.ReadDHCPInterfaceCache(&cacheCreator, pid, ifaceName)).To(Equal(dhcpConfig))

		info, err := os.Lstat(cacheFile)
		Expect(err).NotTo(HaveOccurred())
		Expect(info.Mode()).To(Equal(os.FileMode(0o604)))
		Expect(os.ReadDir(cacheDir)).To(HaveLen(1), "no temporary file should be left behind")
	})

	It("should delete only the config, whatever else is in the cache directory", func() {
		Expect(cache.WriteDHCPInterfaceCache(&cacheCreator, pid, ifaceName, dhcpConfig)).To(Succeed())
		plantedDir := filepath.Join(cacheDir, "."+filepath.Base(cacheFile)+".planted")
		Expect(os.MkdirAll(filepath.Join(plantedDir, "child"), 0o750)).To(Succeed())
		unrelated := filepath.Join(cacheDir, "unrelated")
		Expect(os.WriteFile(unrelated, nil, 0o600)).To(Succeed())

		Expect(cache.DeleteDHCPInterfaceCache(&cacheCreator, pid, ifaceName)).To(Succeed())

		Expect(cacheFile).NotTo(BeAnExistingFile())
		Expect(filepath.Join(plantedDir, "child")).To(BeADirectory())
		Expect(unrelated).To(BeAnExistingFile())
		_, err := cache.ReadDHCPInterfaceCache(&cacheCreator, pid, ifaceName)
		Expect(err).To(MatchError(os.ErrNotExist))
	})

	It("should succeed to delete a config which does not exist", func() {
		Expect(cache.DeleteDHCPInterfaceCache(&cacheCreator, pid, ifaceName)).To(Succeed())
	})

	It("should delete a planted cache file symlink, not the file it refers to", func() {
		outsideFile := filepath.Join(outsideDir, filepath.Base(cacheFile))
		Expect(os.WriteFile(outsideFile, []byte(unchanged), 0o600)).To(Succeed())
		Expect(os.MkdirAll(cacheDir, 0o750)).To(Succeed())
		Expect(os.Symlink(outsideFile, cacheFile)).To(Succeed())

		Expect(cache.DeleteDHCPInterfaceCache(&cacheCreator, pid, ifaceName)).To(Succeed())

		_, err := os.Lstat(cacheFile)
		Expect(err).To(MatchError(os.ErrNotExist))
		Expect(os.ReadFile(outsideFile)).To(BeEquivalentTo(unchanged))
	})

	DescribeTable("should not delete outside of the pod filesystem when the cache directory is a symlink",
		func(linkTarget func() string) {
			outsideFile := filepath.Join(outsideDir, filepath.Base(cacheFile))
			Expect(os.WriteFile(outsideFile, []byte(unchanged), 0o600)).To(Succeed())
			Expect(os.MkdirAll(filepath.Dir(cacheDir), 0o750)).To(Succeed())
			Expect(os.Symlink(linkTarget(), cacheDir)).To(Succeed())

			Expect(cache.DeleteDHCPInterfaceCache(&cacheCreator, pid, ifaceName)).To(Succeed())

			Expect(os.ReadFile(outsideFile)).To(BeEquivalentTo(unchanged))
		},
		Entry("with an absolute target", func() string { return outsideDir }),
		Entry("with a relative target", func() string {
			target, err := filepath.Rel(filepath.Dir(cacheDir), outsideDir)
			Expect(err).NotTo(HaveOccurred())
			return target
		}),
	)

	DescribeTable("should replace a planted cache file without touching the file it refers to",
		func(plant func(target, name string) error) {
			outsideFile := filepath.Join(outsideDir, "file")
			Expect(os.WriteFile(outsideFile, []byte(unchanged), 0o600)).To(Succeed())
			Expect(os.MkdirAll(cacheDir, 0o750)).To(Succeed())
			Expect(plant(outsideFile, cacheFile)).To(Succeed())

			dutils.DefaultOwnershipManager = chmodOwnershipManager{}
			DeferCleanup(dutils.MockDefaultOwnershipManager)

			Expect(cache.WriteDHCPInterfaceCache(&cacheCreator, pid, ifaceName, dhcpConfig)).To(Succeed())

			Expect(os.ReadFile(outsideFile)).To(BeEquivalentTo(unchanged))
			outsideInfo, err := os.Lstat(outsideFile)
			Expect(err).NotTo(HaveOccurred())
			Expect(outsideInfo.Mode()).To(Equal(os.FileMode(0o600)), "the ownership of the outside file should not be changed")

			cacheInfo, err := os.Lstat(cacheFile)
			Expect(err).NotTo(HaveOccurred())
			Expect(cacheInfo.Mode()).To(Equal(os.FileMode(chmodOwnershipManagerMode)), "the ownership of the cache file should be set")
			Expect(os.SameFile(outsideInfo, cacheInfo)).To(BeFalse())
			Expect(cache.ReadDHCPInterfaceCache(&cacheCreator, pid, ifaceName)).To(Equal(dhcpConfig))
		},
		Entry("when it is a symlink", os.Symlink),
		Entry("when it is a hard link", os.Link),
	)

	DescribeTable("should not write outside of the pod filesystem when the cache directory is a symlink",
		func(linkTarget func() string) {
			Expect(os.MkdirAll(filepath.Dir(cacheDir), 0o750)).To(Succeed())
			Expect(os.Symlink(linkTarget(), cacheDir)).To(Succeed())

			Expect(cache.WriteDHCPInterfaceCache(&cacheCreator, pid, ifaceName, dhcpConfig)).NotTo(Succeed())

			Expect(os.ReadDir(outsideDir)).To(BeEmpty())
		},
		Entry("with an absolute target", func() string { return outsideDir }),
		Entry("with a relative target", func() string {
			target, err := filepath.Rel(filepath.Dir(cacheDir), outsideDir)
			Expect(err).NotTo(HaveOccurred())
			return target
		}),
	)

	DescribeTable("should resolve symlinks inside of the pod filesystem relative to its root",
		func(linkTarget string) {
			Expect(os.MkdirAll(filepath.Join(podRoot, "var"), 0o750)).To(Succeed())
			Expect(os.MkdirAll(filepath.Join(podRoot, "run"), 0o750)).To(Succeed())
			Expect(os.Symlink(linkTarget, filepath.Join(podRoot, "var", "run"))).To(Succeed())

			Expect(cache.WriteDHCPInterfaceCache(&cacheCreator, pid, ifaceName, dhcpConfig)).To(Succeed())

			Expect(filepath.Join(podRoot, "run", "kubevirt-private", filepath.Base(cacheFile))).To(BeARegularFile())
		},
		Entry("with an absolute target", "/run"),
		Entry("with a relative target", "../run"),
	)
})

const chmodOwnershipManagerMode = 0o640

// chmodOwnershipManager changes the file mode instead of the owner,
// which makes the file it is applied on observable without requiring privileges.
type chmodOwnershipManager struct {
	dutils.OwnershipManagerInterface
}

func (chmodOwnershipManager) UnsafeSetFileOwnership(file string) error {
	return os.Chmod(file, chmodOwnershipManagerMode)
}
