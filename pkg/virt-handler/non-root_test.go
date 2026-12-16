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

package virthandler

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"go.uber.org/mock/gomock"

	diskutils "kubevirt.io/kubevirt/pkg/ephemeral-disk-utils"
	"kubevirt.io/kubevirt/pkg/safepath"
	"kubevirt.io/kubevirt/pkg/virt-handler/isolation"
)

var _ = Describe("prepareVFIO", func() {
	var (
		res        *isolation.MockIsolationResult
		controller *BaseController
	)

	BeforeEach(func() {
		res = isolation.NewMockIsolationResult(gomock.NewController(GinkgoT()))
		controller = &BaseController{}
	})

	mountRootOf := func(dir string) *safepath.Path {
		root, err := safepath.JoinAndResolveWithRelativeRoot(dir)
		Expect(err).ToNot(HaveOccurred())
		return root
	}

	mockOwnershipManager := func() *diskutils.MockOwnershipManagerInterface {
		originalOwnershipManager := diskutils.DefaultOwnershipManager
		DeferCleanup(func() {
			diskutils.DefaultOwnershipManager = originalOwnershipManager
		})
		ownershipManager := diskutils.NewMockOwnershipManagerInterface(gomock.NewController(GinkgoT()))
		diskutils.DefaultOwnershipManager = ownershipManager
		return ownershipManager
	}

	// createVFIOTree creates dev/vfio with the control device, the given legacy groups and cdevs (mode 0600).
	createVFIOTree := func(groups, cdevs []string) (tempDir, vfioDir string) {
		tempDir = GinkgoT().TempDir()
		vfioDir = filepath.Join(tempDir, "dev", "vfio")
		Expect(os.MkdirAll(filepath.Join(vfioDir, "devices"), 0777)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(vfioDir, "vfio"), nil, 0666)).To(Succeed())
		for _, group := range groups {
			Expect(os.WriteFile(filepath.Join(vfioDir, group), nil, 0600)).To(Succeed())
		}
		for _, cdev := range cdevs {
			Expect(os.WriteFile(filepath.Join(vfioDir, "devices", cdev), nil, 0600)).To(Succeed())
		}
		return tempDir, vfioDir
	}

	It("returns the error when the mount root cannot be resolved", func() {
		res.EXPECT().MountRoot().Return(nil, errors.New("mount root is unavailable"))

		Expect(controller.prepareVFIO(res)).To(MatchError("mount root is unavailable"))
	})

	It("succeeds when the VFIO directory does not exist", func() {
		res.EXPECT().MountRoot().Return(mountRootOf(GinkgoT().TempDir()), nil)

		Expect(controller.prepareVFIO(res)).To(Succeed())
	})

	It("succeeds when the VFIO control device does not exist", func() {
		tempDir := GinkgoT().TempDir()
		Expect(os.MkdirAll(filepath.Join(tempDir, "dev", "vfio"), 0777)).To(Succeed())
		res.EXPECT().MountRoot().Return(mountRootOf(tempDir), nil)

		Expect(controller.prepareVFIO(res)).To(Succeed())
	})

	It("returns the error when the VFIO directory is not a directory", func() {
		tempDir := GinkgoT().TempDir()
		Expect(os.MkdirAll(filepath.Join(tempDir, "dev"), 0777)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(tempDir, "dev", "vfio"), nil, 0666)).To(Succeed())
		res.EXPECT().MountRoot().Return(mountRootOf(tempDir), nil)

		Expect(controller.prepareVFIO(res)).To(MatchError(syscall.ENOTDIR))
	})

	It("chowns VFIO cdevs exposed under the devices directory", func() {
		tempDir := GinkgoT().TempDir()
		vfioDir := filepath.Join(tempDir, "dev", "vfio")
		devicesDir := filepath.Join(vfioDir, "devices")
		Expect(os.MkdirAll(devicesDir, 0777)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(vfioDir, "vfio"), nil, 0666)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(devicesDir, "vfio1"), nil, 0600)).To(Succeed())
		mountRoot := mountRootOf(tempDir)
		res.EXPECT().MountRoot().Return(mountRoot, nil)

		ownershipManager := mockOwnershipManager()

		vfioBasePath, err := mountRoot.AppendAndResolveWithRelativeRoot("dev", "vfio")
		Expect(err).ToNot(HaveOccurred())
		devicesPath, err := safepath.JoinNoFollow(vfioBasePath, "devices")
		Expect(err).ToNot(HaveOccurred())
		cdevPath, err := safepath.JoinNoFollow(devicesPath, "vfio1")
		Expect(err).ToNot(HaveOccurred())
		ownershipManager.EXPECT().SetFileOwnership(gomock.Any()).DoAndReturn(func(path *safepath.Path) error {
			Expect(path.String()).To(Equal(cdevPath.String()))
			return nil
		})

		Expect(controller.prepareVFIO(res)).To(Succeed())
	})

	It("chowns both legacy VFIO groups and cdevs when both are present", func() {
		tempDir, _ := createVFIOTree([]string{"42"}, []string{"vfio0", "vfio1"})
		mountRoot := mountRootOf(tempDir)
		res.EXPECT().MountRoot().Return(mountRoot, nil)
		ownershipManager := mockOwnershipManager()

		vfioBasePath, err := mountRoot.AppendAndResolveWithRelativeRoot("dev", "vfio")
		Expect(err).ToNot(HaveOccurred())
		devicesPath, err := safepath.JoinNoFollow(vfioBasePath, "devices")
		Expect(err).ToNot(HaveOccurred())
		var expected []string
		for _, p := range []struct {
			parent *safepath.Path
			name   string
		}{{vfioBasePath, "42"}, {devicesPath, "vfio0"}, {devicesPath, "vfio1"}} {
			path, err := safepath.JoinNoFollow(p.parent, p.name)
			Expect(err).ToNot(HaveOccurred())
			expected = append(expected, path.String())
		}

		var chowned []string
		ownershipManager.EXPECT().SetFileOwnership(gomock.Any()).Times(3).DoAndReturn(func(path *safepath.Path) error {
			chowned = append(chowned, path.String())
			return nil
		})

		Expect(controller.prepareVFIO(res)).To(Succeed())
		Expect(chowned).To(ConsistOf(expected))
	})

	It("returns the error when setting ownership on a VFIO cdev fails", func() {
		tempDir, _ := createVFIOTree(nil, []string{"vfio1"})
		res.EXPECT().MountRoot().Return(mountRootOf(tempDir), nil)
		ownershipManager := mockOwnershipManager()
		ownershipManager.EXPECT().SetFileOwnership(gomock.Any()).Return(syscall.EPERM)

		Expect(controller.prepareVFIO(res)).To(MatchError(syscall.EPERM))
	})

	It("preserves the 0600 mode of VFIO cdevs", func() {
		tempDir, vfioDir := createVFIOTree(nil, []string{"vfio1"})
		res.EXPECT().MountRoot().Return(mountRootOf(tempDir), nil)
		ownershipManager := mockOwnershipManager()
		ownershipManager.EXPECT().SetFileOwnership(gomock.Any()).Return(nil)

		Expect(controller.prepareVFIO(res)).To(Succeed())
		info, err := os.Stat(filepath.Join(vfioDir, "devices", "vfio1"))
		Expect(err).ToNot(HaveOccurred())
		Expect(info.Mode().Perm()).To(Equal(os.FileMode(0600)))
	})
})
