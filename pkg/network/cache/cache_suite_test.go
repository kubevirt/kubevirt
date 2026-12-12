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
	"sync"
	"testing"

	"kubevirt.io/kubevirt/pkg/network/cache"

	kfs "kubevirt.io/kubevirt/pkg/os/fs"

	"kubevirt.io/client-go/testutils"
)

func TestCache(t *testing.T) {
	testutils.KubeVirtTestSuiteSetup(t)
}

type tempCacheCreator struct {
	once   sync.Once
	tmpDir string
}

func (c *tempCacheCreator) initTmpDir() {
	c.once.Do(func() {
		tmpDir, err := os.MkdirTemp("", "temp-cache")
		if err != nil {
			panic("Unable to create temp cache directory")
		}
		c.tmpDir = tmpDir
	})
}

func (c *tempCacheCreator) New(filePath string) *cache.Cache {
	c.initTmpDir()
	return cache.NewCustomCache("", filePath, kfs.NewWithRootPath(c.tmpDir))
}

func (c *tempCacheCreator) NewAnchored(rootBase, filePath string) *cache.Cache {
	c.initTmpDir()
	// The safepath write branch uses real syscalls, so anchor it in the temp dir.
	realRoot := filepath.Join(c.tmpDir, rootBase)
	if err := os.MkdirAll(filepath.Join(realRoot, filePath), 0o750); err != nil {
		panic("Unable to create temp cache root directory")
	}
	return cache.NewCustomCache(realRoot, filePath, kfs.New())
}
