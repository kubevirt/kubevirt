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
	"fmt"
	"io/fs"
	"os"

	dutils "kubevirt.io/kubevirt/pkg/ephemeral-disk-utils"
	"kubevirt.io/kubevirt/pkg/safepath"
)

// safeFS is a cacheFS backend for writing into a filesystem the caller does not
// fully control (e.g. a container root reached via /proc/<pid>/root). It resolves
// every path under a trusted rootBase anchor with a strictly no-follow walk, so a
// symlink planted in any path component is rejected rather than followed. Paths
// handed to it are relative to rootBase.
type safeFS struct {
	rootBase string
}

// setsFileOwnership marks safeFS as a backend that sets written-file ownership
// itself (see WriteFile), so writeToCachedFile skips the by-path chown.
func (safeFS) setsFileOwnership() {}

// Stat resolves name under rootBase no-follow and stats the leaf without following
// a final symlink. A missing component yields an os.ErrNotExist-matching error; a
// symlink in any component is rejected. It backs Cache.Entry's directory guard.
func (s safeFS) Stat(name string) (os.FileInfo, error) {
	root, err := safepath.JoinAndResolveWithRelativeRoot(s.rootBase)
	if err != nil {
		return nil, err
	}
	leaf, err := safepath.JoinNoFollow(root, name)
	if err != nil {
		return nil, err
	}
	return safepath.StatAtNoFollow(leaf)
}

// MkdirAll is a no-op: WriteFile creates the leaf directory no-follow when missing,
// and nothing else on this backend needs directories created up front.
func (safeFS) MkdirAll(string, os.FileMode) error { return nil }

// WriteFile writes data to name under rootBase no-follow and sets ownership through
// the returned no-follow handle, so neither the write nor the chown can be
// redirected by a planted symlink.
func (s safeFS) WriteFile(name string, data []byte, perm fs.FileMode) error {
	target, err := safepath.WriteFileNoFollow(s.rootBase, name, data, perm)
	if err != nil {
		return err
	}
	return dutils.DefaultOwnershipManager.SetFileOwnership(target)
}

// RemoveAll removes name under rootBase no-follow. A missing file is a no-op.
func (s safeFS) RemoveAll(name string) error {
	return safepath.RemoveFileNoFollow(s.rootBase, name)
}

// ReadFile is unsupported: the cache's only reader is virt-launcher reading its
// own copy locally through the plain backend (see ReadDHCPInterfaceCache).
func (safeFS) ReadFile(string) ([]byte, error) {
	return nil, fmt.Errorf("safe cache backend does not support reads")
}
