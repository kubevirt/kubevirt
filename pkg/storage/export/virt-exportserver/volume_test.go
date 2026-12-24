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

package virtexportserver_test

import (
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"testing/fstest"

	gzip "github.com/klauspost/pgzip"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"kubevirt.io/kubevirt/pkg/storage/export/export"
	virtexportserver "kubevirt.io/kubevirt/pkg/storage/export/virt-exportserver"
)

var _ = Describe("volume", func() {
	serve := func(volume *virtexportserver.Volume, method, target string) *httptest.ResponseRecorder {
		mux := http.NewServeMux()
		for _, route := range volume.Routes() {
			mux.Handle(route.Pattern, route.Handler)
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(method, target, http.NoBody))
		return rec
	}
	get := func(volume *virtexportserver.Volume, target string) *httptest.ResponseRecorder {
		return serve(volume, http.MethodGet, target)
	}

	It("should serve the disk.img of a directory volume on the raw URI", func() {
		volume, err := virtexportserver.NewVolume(
			fstest.MapFS{"vol/disk.img": {Data: []byte("disk")}},
			export.VolumeInfo{Path: "/export-volumes/vol", RawURI: "/volume/v1/disk.img"},
		)
		Expect(err).ToNot(HaveOccurred())

		rec := get(volume, "/volume/v1/disk.img")
		Expect(rec.Code).To(Equal(http.StatusOK))
		Expect(rec.Body.String()).To(Equal("disk"))
	})

	It("should serve a file volume on the raw URI", func() {
		volume, err := virtexportserver.NewVolume(
			fstest.MapFS{"vol": {Data: []byte("disk")}},
			export.VolumeInfo{Path: "/dev/export-volumes/vol", RawURI: "/volume/v1/disk.img"},
		)
		Expect(err).ToNot(HaveOccurred())

		rec := get(volume, "/volume/v1/disk.img")
		Expect(rec.Code).To(Equal(http.StatusOK))
		Expect(rec.Body.String()).To(Equal("disk"))
	})

	It("should serve the gzipped disk on the raw gz URI", func() {
		volume, err := virtexportserver.NewVolume(
			fstest.MapFS{"vol/disk.img": {Data: []byte("disk")}},
			export.VolumeInfo{Path: "/export-volumes/vol", RawGzURI: "/volume/v1/disk.img.gz"},
		)
		Expect(err).ToNot(HaveOccurred())

		rec := get(volume, "/volume/v1/disk.img.gz")
		Expect(rec.Code).To(Equal(http.StatusOK))
		reader, err := gzip.NewReader(rec.Body)
		Expect(err).ToNot(HaveOccurred())
		Expect(io.ReadAll(reader)).To(BeEquivalentTo("disk"))
	})

	It("should set X-Decompressed-Content-Length on the raw gz URI", func() {
		volume, err := virtexportserver.NewVolume(
			fstest.MapFS{"vol/disk.img": {Data: []byte("disk")}},
			export.VolumeInfo{Path: "/export-volumes/vol", RawGzURI: "/volume/v1/disk.img.gz"},
		)
		Expect(err).ToNot(HaveOccurred())

		rec := get(volume, "/volume/v1/disk.img.gz")
		Expect(rec.Code).To(Equal(http.StatusOK))
		Expect(rec.Header().Get("X-Decompressed-Content-Length")).To(Equal("4"))
	})

	It("should reject a POST on the raw gz URI", func() {
		volume, err := virtexportserver.NewVolume(
			fstest.MapFS{"vol/disk.img": {Data: []byte("disk")}},
			export.VolumeInfo{Path: "/export-volumes/vol", RawGzURI: "/volume/v1/disk.img.gz"},
		)
		Expect(err).ToNot(HaveOccurred())

		rec := serve(volume, http.MethodPost, "/volume/v1/disk.img.gz")
		Expect(rec.Code).To(Equal(http.StatusMethodNotAllowed))
		Expect(rec.Header().Get("Allow")).To(Equal(http.MethodGet))
	})

	It("should reject a POST on the archive URI", func() {
		volume, err := virtexportserver.NewVolume(
			fstest.MapFS{"vol/disk.img": {Data: []byte("disk")}},
			export.VolumeInfo{Path: "/export-volumes/vol", ArchiveURI: "/volume/v1/disk.tar.gz"},
		)
		Expect(err).ToNot(HaveOccurred())

		rec := serve(volume, http.MethodPost, "/volume/v1/disk.tar.gz")
		Expect(rec.Code).To(Equal(http.StatusMethodNotAllowed))
		Expect(rec.Header().Get("Allow")).To(Equal(http.MethodGet))
	})

	It("should fail the raw gz URI of a directory volume without a disk.img", func() {
		volume, err := virtexportserver.NewVolume(
			fstest.MapFS{"vol": {Mode: fs.ModeDir}},
			export.VolumeInfo{Path: "/export-volumes/vol", RawGzURI: "/volume/v1/disk.img.gz"},
		)
		Expect(err).ToNot(HaveOccurred())

		rec := get(volume, "/volume/v1/disk.img.gz")
		Expect(rec.Code).To(Equal(http.StatusInternalServerError))
	})

	It("should serve the files of a directory volume under the dir URI", func() {
		volume, err := virtexportserver.NewVolume(
			fstest.MapFS{"vol/data/file.txt": {Data: []byte("file")}},
			export.VolumeInfo{Path: "/export-volumes/vol", DirURI: "/volume/v1/dir/"},
		)
		Expect(err).ToNot(HaveOccurred())

		rec := get(volume, "/volume/v1/dir/data/file.txt")
		Expect(rec.Code).To(Equal(http.StatusOK))
		Expect(rec.Body.String()).To(Equal("file"))
	})

	It("should export a directory volume holding a broken symlink", func() {
		_, err := virtexportserver.NewVolume(
			fstest.MapFS{"vol/link": {Data: []byte("missing"), Mode: fs.ModeSymlink}},
			export.VolumeInfo{Path: "/export-volumes/vol"},
		)
		Expect(err).ToNot(HaveOccurred())
	})

	It("should export a directory volume holding a file whose name is not valid UTF-8", func() {
		_, err := virtexportserver.NewVolume(
			fstest.MapFS{"vol/caf\xe9.txt": {Data: []byte("file")}},
			export.VolumeInfo{Path: "/export-volumes/vol"},
		)
		Expect(err).ToNot(HaveOccurred())
	})

	It("should not export a missing volume", func() {
		_, err := virtexportserver.NewVolume(fstest.MapFS{}, export.VolumeInfo{Path: "/export-volumes/vol"})
		Expect(err).To(MatchError(fs.ErrNotExist))
	})
})
