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
	"fmt"
	"path/filepath"

	dutils "kubevirt.io/kubevirt/pkg/ephemeral-disk-utils"
	"kubevirt.io/kubevirt/pkg/safepath"
)

const cacheFilePerm = 0o604

// AnchoredCache stores an object as JSON under a trusted rootBase anchor, resolving
// its path with the symlink-safe safepath package. Use it, rather than the plain
// Cache, when writing into a filesystem the caller does not fully control (e.g. a
// container root): a symlink planted in any path component is rejected rather than
// followed.
type AnchoredCache struct {
	rootBase string
	path     string
}

// NewCustomAnchoredCache exposes the AnchoredCache constructor so tests can anchor a
// cache at an arbitrary root.
func NewCustomAnchoredCache(rootBase, path string) *AnchoredCache {
	return &AnchoredCache{rootBase: rootBase, path: path}
}

func (_ CacheCreator) NewAnchored(rootBase, filePath string) *AnchoredCache {
	return NewCustomAnchoredCache(rootBase, filePath)
}

// anchoredCacheCreator builds caches anchored at an untrusted root, for writes and
// removals that must not follow symlinks.
type anchoredCacheCreator interface {
	NewAnchored(rootBase, filePath string) *AnchoredCache
}

func (c *AnchoredCache) Entry(path string) *AnchoredCache {
	return NewCustomAnchoredCache(c.rootBase, filepath.Join(c.path, path))
}

// Write marshals data as JSON and writes it under the anchor without following
// symlinks, then sets its ownership through the no-follow handle.
func (c *AnchoredCache) Write(data any) error {
	buf, err := json.MarshalIndent(&data, "", "  ")
	if err != nil {
		return fmt.Errorf("error marshaling cached object: %v", err)
	}

	target, err := safepath.WriteFileNoFollow(c.rootBase, c.path, buf, cacheFilePerm)
	if err != nil {
		return fmt.Errorf("error writing cached object: %v", err)
	}
	return dutils.DefaultOwnershipManager.SetFileOwnership(target)
}

// Delete removes the cache file under the anchor without following symlinks. A
// missing file is a no-op.
func (c *AnchoredCache) Delete() error {
	return safepath.RemoveFileNoFollow(c.rootBase, c.path)
}
