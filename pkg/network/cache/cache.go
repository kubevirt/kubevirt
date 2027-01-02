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

package cache

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	dutils "kubevirt.io/kubevirt/pkg/ephemeral-disk-utils"
	kfs "kubevirt.io/kubevirt/pkg/os/fs"
)

const (
	cacheDirPerm  os.FileMode = 0o750
	cacheFilePerm os.FileMode = 0o604
)

type Cache struct {
	path string
	fs   cacheFS
}

type cacheFS interface {
	Stat(name string) (os.FileInfo, error)
	MkdirAll(path string, perm os.FileMode) error
	RemoveAll(path string) error
	ReadFile(filename string) ([]byte, error)
	WriteFile(filename string, data []byte, perm os.FileMode) error
}

type CacheCreator struct{}

func (CacheCreator) New(filePath string) *Cache {
	return NewCustomCache(filePath, kfs.New())
}

// NewAnchored returns a Cache whose paths are resolved under the untrusted rootBase
// anchor with a strictly no-follow walk. It is the same Cache as New's, only its
// filesystem backend is symlink-safe; use it when writing into a filesystem the
// caller does not fully control (e.g. a container root at /proc/<pid>/root).
func (CacheCreator) NewAnchored(rootBase, filePath string) *Cache {
	return NewCustomCacheAnchored(rootBase, filePath)
}

func NewCustomCache(path string, fs cacheFS) *Cache {
	return &Cache{path, fs}
}

// NewCustomCacheAnchored returns a Cache backed by the symlink-safe, rootBase-anchored
// filesystem. filePath is relative to rootBase.
func NewCustomCacheAnchored(rootBase, filePath string) *Cache {
	return NewCustomCache(filePath, safeFS{rootBase: rootBase})
}

func (c Cache) Entry(path string) (Cache, error) {
	fileInfo, err := c.fs.Stat(c.path)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return Cache{}, fmt.Errorf("unable to define entry: %v", err)
		}
	} else if !fileInfo.IsDir() {
		return Cache{}, fmt.Errorf("unable to define entry: parent cache has an existing store")
	}

	return Cache{
		path: filepath.Join(c.path, path),
		fs:   c.fs,
	}, nil
}

func (c Cache) Read(data any) (any, error) {
	err := readFromCachedFile(c.fs, data, c.path)
	return data, err
}

func (c Cache) Write(data any) error {
	return writeToCachedFile(c.fs, data, c.path)
}

func (c Cache) Delete() error {
	return c.fs.RemoveAll(c.path)
}

type cacheCreator interface {
	New(filePath string) *Cache
}

// anchoredCacheCreator builds caches on the symlink-safe, rootBase-anchored backend.
// Only the DHCP cache write and delete need it; read-only consumers take the plain
// cacheCreator and never see this capability.
type anchoredCacheCreator interface {
	NewAnchored(rootBase, filePath string) *Cache
}

// fileOwnerSettingFS is a cacheFS backend that sets written-file ownership itself,
// as part of WriteFile. writeToCachedFile then skips the by-path chown, which would
// follow symlinks.
type fileOwnerSettingFS interface {
	setsFileOwnership()
}

func writeToCachedFile(fs cacheFS, obj any, fileName string) error {
	if err := fs.MkdirAll(filepath.Dir(fileName), cacheDirPerm); err != nil {
		return err
	}
	buf, err := json.MarshalIndent(&obj, "", "  ")
	if err != nil {
		return fmt.Errorf("error marshaling cached object: %v", err)
	}

	err = fs.WriteFile(fileName, buf, cacheFilePerm)
	if err != nil {
		return fmt.Errorf("error writing cached object: %v", err)
	}
	if _, ok := fs.(fileOwnerSettingFS); ok {
		// The backend set ownership no-follow during WriteFile; a by-path chown here
		// would reintroduce a symlink-following ownership change.
		return nil
	}
	// The plain backend intentionally uses the by-path (symlink-following) chown; the
	// anchored backend sets ownership no-follow during WriteFile and returns above.
	//nolint:staticcheck // deliberate use of the unsafe by-path ownership set
	return dutils.DefaultOwnershipManager.UnsafeSetFileOwnership(fileName)
}

func readFromCachedFile(fs cacheFS, obj any, fileName string) error {
	buf, err := fs.ReadFile(fileName)
	if err != nil {
		return err
	}

	err = json.Unmarshal(buf, &obj)
	if err != nil {
		return fmt.Errorf("error unmarshaling cached object: %v", err)
	}
	return nil
}
