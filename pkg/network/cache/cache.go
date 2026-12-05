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
	"io/fs"
	"os"
	"path/filepath"

	dutils "kubevirt.io/kubevirt/pkg/ephemeral-disk-utils"
	kfs "kubevirt.io/kubevirt/pkg/os/fs"
	"kubevirt.io/kubevirt/pkg/safepath"
)

// Cache stores an object as JSON on the filesystem. An empty rootBase keeps the
// legacy behavior: path is absolute and I/O goes through the injectable cacheFS.
// A non-empty rootBase is a trusted anchor and path is resolved relative to it
// without following symlinks.
type Cache struct {
	rootBase string
	path     string
	fs       cacheFS
}

type cacheFS interface {
	Stat(name string) (os.FileInfo, error)
	MkdirAll(path string, perm os.FileMode) error
	RemoveAll(path string) error
	ReadFile(filename string) ([]byte, error)
	WriteFile(filename string, data []byte, perm fs.FileMode) error
}

type CacheCreator struct{}

// New returns a cache rooted in the caller's own filesystem.
func (_ CacheCreator) New(filePath string) *Cache {
	return NewCustomCache("", filePath, kfs.New())
}

// NewAnchored returns a cache whose filePath is resolved relative to the trusted
// rootBase anchor without following symlinks. Use it when writing into a
// filesystem the caller does not fully control (e.g. a container root).
func (_ CacheCreator) NewAnchored(rootBase, filePath string) *Cache {
	return NewCustomCache(rootBase, filePath, kfs.New())
}

func NewCustomCache(rootBase, path string, fs cacheFS) *Cache {
	return &Cache{rootBase, path, fs}
}

func (c Cache) fullPath() string {
	if c.rootBase == "" {
		return c.path
	}
	return filepath.Join(c.rootBase, c.path)
}

func (c Cache) Entry(path string) (Cache, error) {
	fileInfo, err := c.fs.Stat(c.fullPath())
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return Cache{}, fmt.Errorf("unable to define entry: %v", err)
		}
	} else if !fileInfo.IsDir() {
		return Cache{}, fmt.Errorf("unable to define entry: parent cache has an existing store")
	}

	return Cache{
		rootBase: c.rootBase,
		path:     filepath.Join(c.path, path),
		fs:       c.fs,
	}, nil
}

func (c Cache) Read(data any) (any, error) {
	err := readFromCachedFile(c.fs, data, c.fullPath())
	return data, err
}

func (c Cache) Write(data any) error {
	if c.rootBase == "" {
		return writeToCachedFile(c.fs, data, c.path)
	}
	return writeToCachedFileSafe(c.rootBase, c.path, data)
}

func (c Cache) Delete() error {
	if c.rootBase == "" {
		return c.fs.RemoveAll(c.fullPath())
	}
	return deleteCachedFileSafe(c.rootBase, c.path)
}

type cacheCreator interface {
	New(filePath string) *Cache
}

type anchoredCacheCreator interface {
	NewAnchored(rootBase, filePath string) *Cache
}

func writeToCachedFile(fs cacheFS, obj any, fileName string) error {
	if err := fs.MkdirAll(filepath.Dir(fileName), 0750); err != nil {
		return err
	}
	buf, err := json.MarshalIndent(&obj, "", "  ")
	if err != nil {
		return fmt.Errorf("error marshaling cached object: %v", err)
	}

	err = fs.WriteFile(fileName, buf, 0604)
	if err != nil {
		return fmt.Errorf("error writing cached object: %v", err)
	}
	return dutils.DefaultOwnershipManager.UnsafeSetFileOwnership(fileName)
}

const cacheFilePerm = 0604

// writeToCachedFileSafe writes obj as JSON to relPath resolved relative to the
// rootBase anchor, without following a symlink under the untrusted root.
func writeToCachedFileSafe(rootBase, relPath string, obj any) error {
	buf, err := json.MarshalIndent(&obj, "", "  ")
	if err != nil {
		return fmt.Errorf("error marshaling cached object: %v", err)
	}

	dir, err := resolveCacheDirSafe(rootBase, filepath.Dir(relPath))
	if err != nil {
		return err
	}

	name := filepath.Base(relPath)
	if err := removeExistingLeafSafe(dir, name); err != nil {
		return err
	}
	if err := safepath.TouchAtNoFollow(dir, name, cacheFilePerm); err != nil {
		return fmt.Errorf("error creating cached object: %v", err)
	}

	target, err := safepath.JoinNoFollow(dir, name)
	if err != nil {
		return err
	}
	if err := target.ExecuteNoFollow(func(safePath string) error {
		return os.WriteFile(safePath, buf, cacheFilePerm)
	}); err != nil {
		return fmt.Errorf("error writing cached object: %v", err)
	}

	return dutils.DefaultOwnershipManager.SetFileOwnership(target)
}

// deleteCachedFileSafe removes relPath resolved relative to rootBase without
// following a symlink at any component. The directory is resolved (not created),
// so a missing directory or file is a no-op.
func deleteCachedFileSafe(rootBase, relPath string) error {
	dir, err := safepath.JoinAndResolveWithRelativeRoot(rootBase, filepath.Dir(relPath))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	return removeExistingLeafSafe(dir, filepath.Base(relPath))
}

// resolveCacheDirSafe returns a symlink-safe handle to dir under rootBase,
// creating the final directory component if it is missing (its parent is
// expected to exist, e.g. the kubevirt-private emptyDir mount).
func resolveCacheDirSafe(rootBase, dir string) (*safepath.Path, error) {
	dirPath, err := safepath.JoinAndResolveWithRelativeRoot(rootBase, dir)
	if errors.Is(err, os.ErrNotExist) {
		parent, perr := safepath.JoinAndResolveWithRelativeRoot(rootBase, filepath.Dir(dir))
		if perr != nil {
			return nil, perr
		}
		if merr := safepath.MkdirAtNoFollow(parent, filepath.Base(dir), 0750); merr != nil {
			return nil, merr
		}
		dirPath, err = safepath.JoinAndResolveWithRelativeRoot(rootBase, dir)
	}
	return dirPath, err
}

// removeExistingLeafSafe removes name under dir if it exists as a regular file.
// A missing entry is a no-op. If name exists but is not a resolvable regular
// file (e.g. a planted symlink), the error is returned and no removal is done,
// so a subsequent no-follow create fails loudly instead of following it.
func removeExistingLeafSafe(dir *safepath.Path, name string) error {
	existing, err := safepath.JoinNoFollow(dir, name)
	switch {
	case err == nil:
		return safepath.UnlinkAtNoFollow(existing)
	case errors.Is(err, os.ErrNotExist):
		return nil
	default:
		return err
	}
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
