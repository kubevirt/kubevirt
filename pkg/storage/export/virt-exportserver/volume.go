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

package virtexportserver

import (
	"bytes"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path"
	"strconv"
	"time"

	gzip "github.com/klauspost/pgzip"

	"kubevirt.io/client-go/log"

	"kubevirt.io/kubevirt/pkg/safepath"
	"kubevirt.io/kubevirt/pkg/storage/export/export"
)

var excludeMap = map[string]struct{}{
	"lost+found": {},
}

var _ fs.SubFS = rootFS{}

// rootFS is the fs.FS of an os.Root whose subdirectories are confined to themselves.
type rootFS struct {
	root *os.Root
}

func (r rootFS) Open(name string) (fs.File, error) {
	f, err := r.root.Open(name)
	if err != nil {
		return nil, err
	}
	return f, nil
}

func (r rootFS) Sub(dir string) (fs.FS, error) {
	sub, err := r.root.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	return rootFS{root: sub}, nil
}

type Volume struct {
	info export.VolumeInfo
	fsys fs.FS
	disk string
}

func NewVolume(parent fs.FS, info export.VolumeInfo) (*Volume, error) {
	name := path.Base(info.Path)
	fi, err := fs.Stat(parent, name)
	if err != nil {
		return nil, err
	}
	if !fi.IsDir() {
		if err := checkReadable(parent, name); err != nil {
			return nil, err
		}
		return &Volume{info: info, fsys: parent, disk: name}, nil
	}
	if err := checkDirectoryPermissions(parent, name); err != nil {
		return nil, err
	}
	fsys, err := fs.Sub(parent, name)
	if err != nil {
		return nil, err
	}
	return &Volume{info: info, fsys: fsys, disk: "disk.img"}, nil
}

func (v *Volume) Routes() []Route {
	var routes []Route
	if v.info.ArchiveURI != "" {
		routes = append(routes, Route{Pattern: v.info.ArchiveURI, Handler: archiveHandler(v.fsys, v.info.Path)})
	}
	if v.info.DirURI != "" {
		routes = append(routes, Route{Pattern: v.info.DirURI, Handler: dirHandler(v.info.DirURI, v.info.Path)})
	}
	if v.info.RawURI != "" {
		routes = append(routes, Route{Pattern: v.info.RawURI, Handler: fileHandler(v.fsys, v.disk)})
	}
	if v.info.RawGzURI != "" {
		routes = append(routes, Route{Pattern: v.info.RawGzURI, Handler: gzipHandler(v.fsys, v.disk)})
	}
	return routes
}

type execReader struct {
	cmd    *exec.Cmd
	stdout io.ReadCloser
	stderr io.ReadCloser
}

func (er *execReader) Read(p []byte) (int, error) {
	n, err := er.stdout.Read(p)
	if err == io.EOF {
		if err2 := er.cmd.Wait(); err2 != nil {
			errBytes, _ := io.ReadAll(er.stderr)
			log.Log.Reason(err2).Errorf("Subprocess did not execute successfully, result is: %d\n%s", er.cmd.ProcessState.ExitCode(), string(errBytes))
			return n, err2
		}
	}
	return n, err
}

func (er *execReader) Close() error {
	return er.stdout.Close()
}

func newTarReader(mountPoint string) (io.ReadCloser, error) {
	var excludeArgs []string
	for name := range excludeMap {
		excludeArgs = append(excludeArgs, "--exclude="+name)
	}

	args := []string{"Scv"}
	args = append(args, excludeArgs...)
	args = append(args, ".")

	cmd := exec.Command("/usr/bin/tar", args...)
	cmd.Dir = mountPoint
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err = cmd.Start(); err != nil {
		return nil, err
	}
	return &execReader{cmd: cmd, stdout: stdout, stderr: io.NopCloser(&stderr)}, nil
}

func pipeToGzip(reader io.ReadCloser) io.ReadCloser {
	pr, pw := io.Pipe()
	zw := gzip.NewWriter(pw)

	go func() {
		n, err := io.Copy(zw, reader)
		if err != nil {
			log.Log.Reason(err).Error("error piping to gzip")
		}
		if err = zw.Close(); err != nil {
			log.Log.Reason(err).Error("error closing gzip writer")
		}
		if err = pw.Close(); err != nil {
			log.Log.Reason(err).Error("error closing pipe writer")
		}
		log.Log.Infof("Wrote %d bytes\n", n)
	}()

	return pr
}

func archiveHandler(fsys fs.FS, mountPoint string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodGet {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if err := checkDirectoryPermissions(fsys, "."); err != nil {
			log.Log.Reason(err).Errorf("error reading %s", mountPoint)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}

		tarReader, err := newTarReader(mountPoint)
		if err != nil {
			log.Log.Reason(err).Error("error creating tar reader")
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		defer tarReader.Close()
		gzipReader := pipeToGzip(tarReader)
		defer gzipReader.Close()
		n, err := io.Copy(w, gzipReader)
		if err != nil {
			log.Log.Reason(err).Error("error writing response body")
		}
		log.Log.Infof("Wrote %d bytes\n", n)
	})
}

func gzipHandler(fsys fs.FS, name string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodGet {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		f, err := http.FS(fsys).Open(name)
		if err != nil {
			log.Log.Reason(err).Errorf("error opening the disk of %s", req.URL.Path)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		defer f.Close()
		size, err := fileSize(f)
		if err != nil {
			log.Log.Reason(err).Warningf("unable to determine the size of the disk of %s, skipping X-Decompressed-Content-Length header", req.URL.Path)
		} else if size > 0 {
			w.Header().Set("X-Decompressed-Content-Length", strconv.FormatInt(size, 10))
		}
		gzipReader := pipeToGzip(f)
		defer gzipReader.Close()
		n, err := io.Copy(w, gzipReader)
		if err != nil {
			log.Log.Reason(err).Error("error writing response body")
		}
		log.Log.Infof("Wrote %d bytes\n", n)
	})
}

func fileSize(f io.Seeker) (int64, error) {
	size, err := f.Seek(0, io.SeekEnd)
	if err != nil {
		return 0, err
	}
	_, err = f.Seek(0, io.SeekStart)
	return size, err
}

// symlinkSafeDir is an http.FileSystem that prevents symlink traversal outside root.
// Unlike http.Dir, it resolves symlinks via safepath and rejects any that escape the
// root boundary, preventing attackers from reading files outside the exported PVC.
type symlinkSafeDir struct {
	root string
}

func (d symlinkSafeDir) Open(name string) (http.File, error) {
	cleanName := path.Clean("/" + name)
	if cleanName == "/" {
		cleanName = "."
	} else {
		cleanName = cleanName[1:]
	}

	resolved, err := safepath.JoinAndResolveWithRelativeRoot(d.root, cleanName)
	if err != nil {
		return nil, err
	}

	fd, err := safepath.OpenAtNoFollow(resolved)
	if err != nil {
		return nil, err
	}
	defer fd.Close()

	return os.Open(fd.SafePath())
}

func dirHandler(uri, mountPoint string) http.Handler {
	return http.StripPrefix(uri, http.FileServer(symlinkSafeDir{root: mountPoint}))
}

func fileHandler(fsys fs.FS, name string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f, err := http.FS(fsys).Open(name)
		if err != nil {
			log.Log.Reason(err).Errorf("error opening the disk of %s", r.URL.Path)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		defer f.Close()
		http.ServeContent(w, r, "disk.img", time.Time{}, f)
	})
}

func checkReadable(fsys fs.FS, name string) error {
	file, err := fsys.Open(name)
	if err != nil {
		return err
	}
	return file.Close()
}

func checkDirectoryPermissions(fsys fs.FS, dir string) error {
	entries, err := fs.ReadDir(fsys, dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if _, excluded := excludeMap[entry.Name()]; excluded || entry.Type()&fs.ModeSymlink != 0 {
			continue
		}
		if err := checkReadable(fsys, path.Join(dir, entry.Name())); err != nil {
			return err
		}
	}
	return nil
}
