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
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("volume", func() {
	Context("dirHandler symlink safety", func() {
		It("should serve files within the mount root", func() {
			root := GinkgoT().TempDir()
			Expect(os.WriteFile(filepath.Join(root, "hello.txt"), []byte("hello"), 0644)).To(Succeed())

			req := httptest.NewRequest(http.MethodGet, "/volumes/pvc/dir/hello.txt", nil)
			rec := httptest.NewRecorder()
			dirHandler("/volumes/pvc/dir/", root).ServeHTTP(rec, req)

			Expect(rec.Code).To(Equal(http.StatusOK))
			Expect(rec.Body.String()).To(Equal("hello"))
		})

		It("should block symlinks pointing outside the mount root", func() {
			root := GinkgoT().TempDir()
			outside := GinkgoT().TempDir()
			Expect(os.WriteFile(filepath.Join(outside, "secret"), []byte("ESCAPED"), 0600)).To(Succeed())
			Expect(os.Symlink(filepath.Join(outside, "secret"), filepath.Join(root, "escape-link"))).To(Succeed())

			req := httptest.NewRequest(http.MethodGet, "/volumes/pvc/dir/escape-link", nil)
			rec := httptest.NewRecorder()
			dirHandler("/volumes/pvc/dir/", root).ServeHTTP(rec, req)

			Expect(rec.Code).To(Equal(http.StatusNotFound))
		})

		It("should allow symlinks that stay within the mount root", func() {
			root := GinkgoT().TempDir()
			Expect(os.MkdirAll(filepath.Join(root, "subdir"), 0755)).To(Succeed())
			Expect(os.WriteFile(filepath.Join(root, "subdir", "data.txt"), []byte("internal"), 0644)).To(Succeed())
			Expect(os.Symlink("subdir/data.txt", filepath.Join(root, "internal-link"))).To(Succeed())

			req := httptest.NewRequest(http.MethodGet, "/volumes/pvc/dir/internal-link", nil)
			rec := httptest.NewRecorder()
			dirHandler("/volumes/pvc/dir/", root).ServeHTTP(rec, req)

			Expect(rec.Code).To(Equal(http.StatusOK))
			Expect(rec.Body.String()).To(Equal("internal"))
		})

		It("should block path traversal via dot-dot segments", func() {
			root := GinkgoT().TempDir()
			outside := GinkgoT().TempDir()
			Expect(os.WriteFile(filepath.Join(outside, "secret"), []byte("ESCAPED"), 0600)).To(Succeed())

			req := httptest.NewRequest(http.MethodGet, "/volumes/pvc/dir/../../"+filepath.Base(outside)+"/secret", nil)
			rec := httptest.NewRecorder()
			dirHandler("/volumes/pvc/dir/", root).ServeHTTP(rec, req)

			Expect(rec.Code).To(Equal(http.StatusNotFound))
			Expect(rec.Body.String()).ToNot(ContainSubstring("ESCAPED"))
		})

		It("should block symlink to absolute path outside root", func() {
			root := GinkgoT().TempDir()
			Expect(os.Symlink("/etc/hostname", filepath.Join(root, "host-link"))).To(Succeed())

			req := httptest.NewRequest(http.MethodGet, "/volumes/pvc/dir/host-link", nil)
			rec := httptest.NewRecorder()
			dirHandler("/volumes/pvc/dir/", root).ServeHTTP(rec, req)

			Expect(rec.Code).To(Equal(http.StatusNotFound))
		})

		It("should serve the root directory listing", func() {
			root := GinkgoT().TempDir()
			Expect(os.WriteFile(filepath.Join(root, "file.txt"), []byte("content"), 0644)).To(Succeed())

			req := httptest.NewRequest(http.MethodGet, "/volumes/pvc/dir/", nil)
			rec := httptest.NewRecorder()
			dirHandler("/volumes/pvc/dir/", root).ServeHTTP(rec, req)

			Expect(rec.Code).To(Equal(http.StatusOK))
			Expect(rec.Body.String()).To(ContainSubstring("file.txt"))
		})
	})

	Context("gzipHandler", func() {
		It("should set X-Decompressed-Content-Length header", func() {
			f, err := os.CreateTemp(GinkgoT().TempDir(), "disk*.img")
			Expect(err).ToNot(HaveOccurred())
			data := []byte("decompressed content for testing")
			_, err = f.Write(data)
			Expect(err).ToNot(HaveOccurred())
			Expect(f.Close()).To(Succeed())

			handler := gzipHandler(f.Name())
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/disk.img.gz", http.NoBody)
			handler.ServeHTTP(rec, req)

			Expect(rec.Code).To(Equal(http.StatusOK))
			Expect(rec.Header().Get("X-Decompressed-Content-Length")).To(Equal(fmt.Sprintf("%d", len(data))))
		})

		It("should reject non-GET requests", func() {
			handler := gzipHandler("/nonexistent")
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, "/disk.img.gz", http.NoBody)
			handler.ServeHTTP(rec, req)

			Expect(rec.Code).To(Equal(http.StatusBadRequest))
		})

		It("should return 500 for nonexistent file", func() {
			handler := gzipHandler("/nonexistent/disk.img")
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/disk.img.gz", http.NoBody)
			handler.ServeHTTP(rec, req)

			Expect(rec.Code).To(Equal(http.StatusInternalServerError))
		})
	})
})
