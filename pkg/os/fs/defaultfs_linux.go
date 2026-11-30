//go:build linux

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

package fs

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"kubevirt.io/client-go/log"

	"kubevirt.io/kubevirt/pkg/safepath"
)

const noFollowDirPerm = 0o750

// WriteFileNoFollow atomically replaces the file at relPath, which is located beneath the trusted root.
// Everything beneath root is considered to be controlled by an untrusted party:
// symlinks are resolved relative to root and can therefore not escape it,
// and the data is never written through an already existing file.
// Missing directories beneath root are created.
// Before the file is moved to its final location, setOwnership is called with a path
// which is bound to the newly written file and can not be redirected to another file.
func (fs *DefaultFs) WriteFileNoFollow(
	root, relPath string, data []byte, perm os.FileMode, setOwnership func(path string) error,
) error {
	relPath, err := cleanRelPath(root, relPath)
	if err != nil {
		return err
	}

	dir, err := mkdirAllNoFollow(fs.prefix(root), filepath.Dir(relPath))
	if err != nil {
		return err
	}
	return dir.ExecuteNoFollow(func(safeDir string) error {
		fileName := filepath.Base(relPath)
		warnOnUnexpectedEntry(filepath.Join(safeDir, fileName), filepath.Join(root, relPath))
		return replaceFile(safeDir, fileName, data, perm, setOwnership)
	})
}

// RemoveAllNoFollow removes relPath, which is located beneath the trusted root.
// Symlinks in the parent directories are resolved relative to root and can therefore not escape it,
// the removed entry itself is never followed.
// No other entry of the parent directory is touched.
// It is not an error if the path does not exist.
func (fs *DefaultFs) RemoveAllNoFollow(root, relPath string) error {
	relPath, err := cleanRelPath(root, relPath)
	if err != nil {
		return err
	}

	dir, err := safepath.JoinAndResolveWithRelativeRoot(fs.prefix(root), filepath.Dir(relPath))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	return dir.ExecuteNoFollow(func(safeDir string) error {
		return os.RemoveAll(filepath.Join(safeDir, filepath.Base(relPath)))
	})
}

func cleanRelPath(root, relPath string) (string, error) {
	relPath = filepath.Clean(relPath)
	if !filepath.IsLocal(relPath) || relPath == "." {
		return "", fmt.Errorf("path %q is not a file beneath %q", relPath, root)
	}
	return relPath, nil
}

// warnOnUnexpectedEntry logs when the entry about to be replaced was not created by WriteFileNoFollow,
// as this may indicate that it was planted to redirect the write.
func warnOnUnexpectedEntry(path, displayPath string) {
	info, err := os.Lstat(path)
	if err != nil {
		return
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !info.Mode().IsRegular() || ok && stat.Nlink > 1 {
		log.Log.Warningf("replacing %s, which is not a regular file with a single link (mode: %s)", displayPath, info.Mode())
	}
}

// mkdirAllNoFollow returns the directory relDir beneath root and creates its missing path elements.
func mkdirAllNoFollow(root, relDir string) (*safepath.Path, error) {
	dir, err := safepath.JoinAndResolveWithRelativeRoot(root)
	if err != nil {
		return nil, err
	}
	if relDir == "." {
		return dir, nil
	}

	elems := strings.Split(relDir, string(os.PathSeparator))
	for i, elem := range elems {
		next, err := safepath.JoinAndResolveWithRelativeRoot(root, elems[:i+1]...)
		if errors.Is(err, os.ErrNotExist) {
			if mkdirErr := safepath.MkdirAtNoFollow(dir, elem, noFollowDirPerm); mkdirErr != nil && !errors.Is(mkdirErr, os.ErrExist) {
				return nil, mkdirErr
			}
			next, err = safepath.JoinAndResolveWithRelativeRoot(root, elems[:i+1]...)
		}
		if err != nil {
			return nil, err
		}
		dir = next
	}
	return dir, nil
}

// replaceFile writes the data to a new file inside safeDir and renames it to fileName.
// An existing fileName is replaced but never opened, regardless of what it is or points to.
func replaceFile(safeDir, fileName string, data []byte, perm os.FileMode, setOwnership func(path string) error) error {
	tmpFile, err := os.CreateTemp(safeDir, "."+fileName+".*")
	if err != nil {
		return err
	}

	err = errors.Join(
		populateFile(tmpFile, data, perm, setOwnership),
		tmpFile.Close(),
	)
	if err == nil {
		err = os.Rename(tmpFile.Name(), filepath.Join(safeDir, fileName))
	}
	if err != nil {
		_ = os.Remove(tmpFile.Name())
	}
	return err
}

func populateFile(file *os.File, data []byte, perm os.FileMode, setOwnership func(path string) error) error {
	if _, err := file.Write(data); err != nil {
		return err
	}
	if err := file.Chmod(perm); err != nil {
		return err
	}
	return setOwnership(fmt.Sprintf("/proc/self/fd/%d", file.Fd()))
}
