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
)

type Cache struct {
	path string
	fs   cacheFS
	// root is a trusted directory which contains path, set by untrustedEntry.
	// When set, everything beneath it is considered to be controlled by an untrusted party.
	root string
}

type cacheFS interface {
	Stat(name string) (os.FileInfo, error)
	MkdirAll(path string, perm os.FileMode) error
	RemoveAll(path string) error
	ReadFile(filename string) ([]byte, error)
	WriteFile(filename string, data []byte, perm fs.FileMode) error
	WriteFileNoFollow(root, relPath string, data []byte, perm fs.FileMode, setOwnership func(path string) error) error
	RemoveAllNoFollow(root, relPath string) error
}

type CacheCreator struct{}

func (_ CacheCreator) New(filePath string) *Cache {
	return NewCustomCache(filePath, kfs.New())
}

func NewCustomCache(path string, fs cacheFS) *Cache {
	return &Cache{path: path, fs: fs}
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
		root: c.root,
	}, nil
}

// untrustedEntry returns a cache located at path beneath this cache.
// The location of this cache is trusted, but everything beneath it is considered
// to be controlled by an untrusted party, including the entries of the returned cache.
func (c Cache) untrustedEntry(path string) *Cache {
	return &Cache{
		path: filepath.Join(c.path, path),
		fs:   c.fs,
		root: c.path,
	}
}

func (c Cache) Read(data any) (any, error) {
	err := readFromCachedFile(c.fs, data, c.path)
	return data, err
}

func (c Cache) Write(data any) error {
	if c.root != "" {
		return writeToCachedFileNoFollow(c.fs, data, c.root, c.path)
	}
	return writeToCachedFile(c.fs, data, c.path)
}

func (c Cache) Delete() error {
	if c.root != "" {
		relPath, err := filepath.Rel(c.root, c.path)
		if err != nil {
			return err
		}
		return c.fs.RemoveAllNoFollow(c.root, relPath)
	}
	return c.fs.RemoveAll(c.path)
}

type cacheCreator interface {
	New(filePath string) *Cache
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

func writeToCachedFileNoFollow(fs cacheFS, obj any, root, fileName string) error {
	relPath, err := filepath.Rel(root, fileName)
	if err != nil {
		return err
	}
	buf, err := json.MarshalIndent(&obj, "", "  ")
	if err != nil {
		return fmt.Errorf("error marshaling cached object: %v", err)
	}

	// UnsafeSetFileOwnership is safe to use here: it receives a /proc/self/fd path
	// which is bound to the newly written file and can not be redirected to another file.
	err = fs.WriteFileNoFollow(root, relPath, buf, 0o604, dutils.DefaultOwnershipManager.UnsafeSetFileOwnership)
	if err != nil {
		return fmt.Errorf("error writing cached object: %v", err)
	}
	return nil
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
