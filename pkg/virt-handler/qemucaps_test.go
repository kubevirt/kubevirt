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
	"fmt"
	"os"
	"path/filepath"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"go.uber.org/mock/gomock"

	v1 "kubevirt.io/api/core/v1"

	diskutils "kubevirt.io/kubevirt/pkg/ephemeral-disk-utils"
	"kubevirt.io/kubevirt/pkg/safepath"
	"kubevirt.io/kubevirt/pkg/testutils"
	"kubevirt.io/kubevirt/pkg/virt-handler/isolation"
)

const (
	capsFileName    = "3c76bc41d59c0c7314b1ae8e63f4f765d2cf16abaeea081b3ca1f5d8732f7bb1.xml"
	capsFileContent = "<qemuCaps>cached</qemuCaps>"
	launcherLabel   = "system_u:object_r:container_file_t:s0:c715,c719"
)

// recordingOwnershipManager stands in for the chown to the launcher user,
// which a unit test cannot perform.
type recordingOwnershipManager struct {
	paths []string
	err   error
}

func (r *recordingOwnershipManager) SetFileOwnership(file *safepath.Path) error {
	base, err := file.Base()
	Expect(err).ToNot(HaveOccurred())
	r.paths = append(r.paths, base)
	return r.err
}

func (r *recordingOwnershipManager) UnsafeSetFileOwnership(string) error {
	Fail("UnsafeSetFileOwnership resolves a path outside of safepath and must not be used here")
	return nil
}

type recordedLabel struct {
	file  string
	label string
}

// publishedName turns the staging name ".<name>.tmp<random>" back into the
// name the file will carry once it is renamed into place.
func publishedName(stagedPath string) string {
	name := strings.TrimPrefix(filepath.Base(stagedPath), ".")
	if i := strings.LastIndex(name, ".tmp"); i >= 0 {
		name = name[:i]
	}
	return name
}

var _ = Describe("QEMU capability cache", func() {
	var (
		sourceDir   string
		launcherDir string
		capsDir     string
		ownership   *recordingOwnershipManager
		labelled    []recordedLabel
		labelErr    error
	)

	launcherRoot := func() *safepath.Path {
		root, err := safepath.JoinAndResolveWithRelativeRoot(launcherDir)
		Expect(err).ToNot(HaveOccurred())
		return root
	}

	// createCapsDir stands in for virtqemud, which creates its cache
	// directory as the launcher user when the qemu driver initializes.
	createCapsDir := func() {
		Expect(os.MkdirAll(capsDir, 0o755)).To(Succeed())
	}

	entriesIn := func(dir string) []string {
		entries, err := os.ReadDir(dir)
		Expect(err).ToNot(HaveOccurred())
		names := make([]string, 0, len(entries))
		for _, entry := range entries {
			names = append(names, entry.Name())
		}
		return names
	}

	BeforeEach(func() {
		sourceDir = GinkgoT().TempDir()
		launcherDir = GinkgoT().TempDir()
		capsDir = filepath.Join(launcherDir, qemuCapsTargetDir)

		Expect(os.WriteFile(filepath.Join(sourceDir, capsFileName), []byte(capsFileContent), 0o644)).To(Succeed())

		ownership = &recordingOwnershipManager{}
		originalOwnership := diskutils.DefaultOwnershipManager
		diskutils.DefaultOwnershipManager = ownership
		DeferCleanup(func() { diskutils.DefaultOwnershipManager = originalOwnership })

		labelled = nil
		labelErr = nil
		originalSetxattr := fsetxattr
		fsetxattr = func(fd int, attr string, data []byte, _ int) error {
			Expect(attr).To(Equal(selinuxXattr))
			target, err := os.Readlink(fmt.Sprintf("/proc/self/fd/%d", fd))
			Expect(err).ToNot(HaveOccurred())

			// libvirt must never be able to open a cache entry that is not
			// finished: a torn read sends it down the re-probe path, and if
			// it then cannot save the result the domain define fails. Check
			// the name this particular file will be published under, in the
			// directory it is really being staged in.
			_, statErr := os.Stat(filepath.Join(filepath.Dir(target), publishedName(target)))
			Expect(statErr).To(MatchError(os.ErrNotExist), "the cache was published before it was prepared")

			labelled = append(labelled, recordedLabel{file: filepath.Base(target), label: string(data)})
			return labelErr
		}
		DeferCleanup(func() { fsetxattr = originalSetxattr })
	})

	Context("seeding a launcher", func() {
		It("installs a cache file the launcher does not have yet", func() {
			createCapsDir()

			copied, err := seedQEMUCapabilities(sourceDir, launcherRoot(), launcherLabel)
			Expect(err).ToNot(HaveOccurred())
			Expect(copied).To(Equal(1))

			installed := filepath.Join(capsDir, capsFileName)
			Expect(os.ReadFile(installed)).To(BeEquivalentTo(capsFileContent))

			info, err := os.Stat(installed)
			Expect(err).ToNot(HaveOccurred())
			Expect(info.Mode().Perm()).To(Equal(os.FileMode(0o644)), "libvirt reads this as the launcher user")
		})

		It("hands the file to the launcher user and category before publishing it", func() {
			createCapsDir()

			_, err := seedQEMUCapabilities(sourceDir, launcherRoot(), launcherLabel)
			Expect(err).ToNot(HaveOccurred())

			// libvirt replaces an entry it rejects. If the file it finds is
			// not its own to write, virFileCacheNewData throws the freshly
			// probed capabilities away and the domain define fails.
			Expect(ownership.paths).To(HaveLen(1))
			Expect(labelled).To(HaveLen(1))
			Expect(labelled[0].label).To(Equal(launcherLabel))

			// Both happen while the file is still staged, so the launcher
			// never sees an entry it cannot replace.
			Expect(ownership.paths[0]).To(HavePrefix("."), "ownership was set after publishing")
			Expect(labelled[0].file).To(HavePrefix("."), "the label was set after publishing")
			Expect(labelled[0].file).To(ContainSubstring(capsFileName))
		})

		It("publishes the file atomically and leaves no staging file behind", func() {
			createCapsDir()

			_, err := seedQEMUCapabilities(sourceDir, launcherRoot(), launcherLabel)
			Expect(err).ToNot(HaveOccurred())

			Expect(entriesIn(capsDir)).To(ConsistOf(capsFileName))
		})

		It("skips the SELinux label when the node does not use SELinux", func() {
			createCapsDir()

			copied, err := seedQEMUCapabilities(sourceDir, launcherRoot(), "")
			Expect(err).ToNot(HaveOccurred())
			Expect(copied).To(Equal(1))
			Expect(labelled).To(BeEmpty())
		})

		It("leaves a cache file that is already there alone", func() {
			createCapsDir()
			installed := filepath.Join(capsDir, capsFileName)
			Expect(os.WriteFile(installed, []byte("written by libvirt"), 0o644)).To(Succeed())

			copied, err := seedQEMUCapabilities(sourceDir, launcherRoot(), launcherLabel)
			Expect(err).ToNot(HaveOccurred())
			Expect(copied).To(BeZero())
			Expect(os.ReadFile(installed)).To(BeEquivalentTo("written by libvirt"))
			Expect(ownership.paths).To(BeEmpty())
			Expect(labelled).To(BeEmpty())
		})

		It("only considers capability caches in the source directory", func() {
			createCapsDir()
			Expect(os.WriteFile(filepath.Join(sourceDir, "notes.txt"), []byte("skip"), 0o644)).To(Succeed())
			Expect(os.WriteFile(filepath.Join(sourceDir, ".hidden.xml"), []byte("skip"), 0o644)).To(Succeed())
			Expect(os.Mkdir(filepath.Join(sourceDir, "nested.xml"), 0o755)).To(Succeed())

			copied, err := seedQEMUCapabilities(sourceDir, launcherRoot(), launcherLabel)
			Expect(err).ToNot(HaveOccurred())
			Expect(copied).To(Equal(1))
			Expect(entriesIn(capsDir)).To(ConsistOf(capsFileName))
		})

		It("does nothing when the node has no capability cache", func() {
			createCapsDir()

			copied, err := seedQEMUCapabilities(filepath.Join(GinkgoT().TempDir(), "missing"), launcherRoot(), launcherLabel)
			Expect(err).ToNot(HaveOccurred())
			Expect(copied).To(BeZero())
			Expect(entriesIn(capsDir)).To(BeEmpty())
		})
	})

	Context("when virtqemud has not created its cache directory yet", func() {
		It("waits instead of creating one", func() {
			copied, err := seedQEMUCapabilities(sourceDir, launcherRoot(), launcherLabel)
			Expect(err).ToNot(HaveOccurred())
			Expect(copied).To(BeZero())

			// A directory created here would belong to root, and libvirt
			// could then no longer replace a cache entry it rejects.
			Expect(entriesIn(launcherDir)).To(BeEmpty())
		})
	})

	Context("more than one cache file", func() {
		const secondName = "9f1c0a7d4e2b6358a1d0c4f7e8b2a5c3d6f9e0b1a2c3d4e5f60718293a4b5c6d.xml"

		BeforeEach(func() {
			// The node-labeller also probes the cross-arch emulator, so the
			// source directory normally holds more than one entry.
			Expect(os.WriteFile(filepath.Join(sourceDir, secondName), []byte("<qemuCaps>other</qemuCaps>"), 0o644)).To(Succeed())
			createCapsDir()
		})

		It("installs all of them", func() {
			copied, err := seedQEMUCapabilities(sourceDir, launcherRoot(), launcherLabel)
			Expect(err).ToNot(HaveOccurred())
			Expect(copied).To(Equal(2))
			Expect(entriesIn(capsDir)).To(ConsistOf(capsFileName, secondName))
		})

		It("reports what it managed to install when a later file fails", func() {
			failing := ""
			originalSetxattr := fsetxattr
			fsetxattr = func(fd int, attr string, data []byte, flags int) error {
				target, err := os.Readlink(fmt.Sprintf("/proc/self/fd/%d", fd))
				Expect(err).ToNot(HaveOccurred())
				if failing != "" && strings.Contains(target, failing) {
					return errors.New("fsetxattr denied")
				}
				return originalSetxattr(fd, attr, data, flags)
			}
			DeferCleanup(func() { fsetxattr = originalSetxattr })

			// Fail whichever file is handled second, so the assertion does not
			// depend on ReadDir ordering.
			names, err := qemuCapsXMLFiles(sourceDir)
			Expect(err).ToNot(HaveOccurred())
			Expect(names).To(HaveLen(2))
			failing = names[1]

			copied, err := seedQEMUCapabilities(sourceDir, launcherRoot(), launcherLabel)
			Expect(err).To(MatchError(ContainSubstring(names[1])))
			Expect(copied).To(Equal(1), "the first file was installed and should be counted")
			Expect(entriesIn(capsDir)).To(ConsistOf(names[0]), "the failed file must leave nothing behind")
		})
	})

	// The launcher owns /var/run/kubevirt-private and can replace anything
	// under it. virt-handler runs as root with the host mounted, so following
	// one of its symlinks would be a way out of the pod.
	Context("when the launcher plants a symlink", func() {
		It("confines an absolute symlink to the launcher root", func() {
			parent := filepath.Join(launcherDir, filepath.Dir(qemuCapsTargetDir))
			Expect(os.MkdirAll(parent, 0o755)).To(Succeed())
			Expect(os.MkdirAll(filepath.Join(launcherDir, "escape-target"), 0o755)).To(Succeed())
			Expect(os.Symlink("/escape-target", filepath.Join(parent, "capabilities"))).To(Succeed())

			copied, err := seedQEMUCapabilities(sourceDir, launcherRoot(), launcherLabel)
			Expect(err).ToNot(HaveOccurred())
			Expect(copied).To(Equal(1))

			// Resolved as if the launcher root were "/", so the write stays
			// inside the pod instead of landing on the host.
			Expect(entriesIn(filepath.Join(launcherDir, "escape-target"))).To(ConsistOf(capsFileName))
			Expect("/escape-target").ToNot(BeAnExistingFile())
		})

		It("does not write through a symlink left at the published name", func() {
			createCapsDir()
			outside := filepath.Join(launcherDir, "outside.xml")
			Expect(os.Symlink(outside, filepath.Join(capsDir, capsFileName))).To(Succeed())

			// safepath refuses the name outright, so nothing is written
			// through the link. Refusing is fine: a launcher that does this
			// only denies itself the optimization and gets today's probe.
			copied, err := seedQEMUCapabilities(sourceDir, launcherRoot(), launcherLabel)
			Expect(err).To(MatchError(ContainSubstring("symlink")))
			Expect(copied).To(BeZero())
			Expect(outside).ToNot(BeAnExistingFile())

			info, err := os.Lstat(filepath.Join(capsDir, capsFileName))
			Expect(err).ToNot(HaveOccurred())
			Expect(info.Mode()&os.ModeSymlink).ToNot(BeZero(), "the planted link should have been left untouched")
		})
	})

	Context("when a step fails", func() {
		assertNothingPublished := func() {
			GinkgoHelper()
			Expect(entriesIn(capsDir)).To(BeEmpty(), "a staging file or a partially prepared cache was left behind")
		}

		It("publishes nothing when the label cannot be set", func() {
			createCapsDir()
			labelErr = errors.New("fsetxattr denied")

			copied, err := seedQEMUCapabilities(sourceDir, launcherRoot(), launcherLabel)
			Expect(err).To(MatchError(ContainSubstring("fsetxattr denied")))
			Expect(copied).To(BeZero())
			assertNothingPublished()
		})

		It("publishes nothing when the ownership cannot be handed over", func() {
			createCapsDir()
			ownership.err = errors.New("chown denied")

			copied, err := seedQEMUCapabilities(sourceDir, launcherRoot(), launcherLabel)
			Expect(err).To(MatchError(ContainSubstring("chown denied")))
			Expect(copied).To(BeZero())
			assertNothingPublished()
		})

		It("names the file it could not install", func() {
			createCapsDir()
			labelErr = errors.New("fsetxattr denied")

			_, err := seedQEMUCapabilities(sourceDir, launcherRoot(), launcherLabel)
			Expect(err).To(MatchError(ContainSubstring(capsFileName)))
		})

		It("refuses a source file that is not a capability cache", func() {
			createCapsDir()
			oversized := strings.Repeat("a", qemuCapsMaxFileSize+1)
			Expect(os.WriteFile(filepath.Join(sourceDir, capsFileName), []byte(oversized), 0o644)).To(Succeed())

			_, err := seedQEMUCapabilities(sourceDir, launcherRoot(), launcherLabel)
			Expect(err).To(MatchError(ContainSubstring("not a qemu capability cache")))
			assertNothingPublished()
		})
	})
})

var _ = Describe("shouldSeedQEMUCapabilities", func() {
	const thisNode = "node01"

	var controller *BaseController

	controllerWithEmulation := func(useEmulation bool) *BaseController {
		config, _, _ := testutils.NewFakeClusterConfigUsingKVConfig(&v1.KubeVirtConfiguration{
			DeveloperConfiguration: &v1.DeveloperConfiguration{UseEmulation: useEmulation},
		})
		return &BaseController{host: thisNode, clusterConfig: config}
	}

	BeforeEach(func() {
		controller = controllerWithEmulation(false)
	})

	nonRootVMI := func(phase v1.VirtualMachineInstancePhase) *v1.VirtualMachineInstance {
		return &v1.VirtualMachineInstance{
			Status: v1.VirtualMachineInstanceStatus{
				Phase:       phase,
				RuntimeUser: 107,
			},
		}
	}

	migratingTo := func(node string) *v1.VirtualMachineInstance {
		vmi := nonRootVMI(v1.Running)
		vmi.Status.MigrationState = &v1.VirtualMachineInstanceMigrationState{TargetNode: node}
		return vmi
	}

	It("seeds a non-root launcher that has not defined its domain yet", func() {
		Expect(controller.shouldSeedQEMUCapabilities(nonRootVMI(v1.Scheduled))).To(BeTrue())
	})

	It("seeds a migration target on this node, which still has to define the domain", func() {
		Expect(controller.shouldSeedQEMUCapabilities(migratingTo(thisNode))).To(BeTrue())
	})

	It("skips a migration target on another node", func() {
		Expect(controller.shouldSeedQEMUCapabilities(migratingTo("node02"))).To(BeFalse())
	})

	It("skips a migration that is already done", func() {
		vmi := migratingTo(thisNode)
		vmi.Status.MigrationState.Completed = true
		Expect(controller.shouldSeedQEMUCapabilities(vmi)).To(BeFalse())
	})

	It("skips a running VMI, whose domain is already defined", func() {
		Expect(controller.shouldSeedQEMUCapabilities(nonRootVMI(v1.Running))).To(BeFalse())
	})

	DescribeTable("skips a VMI that can no longer benefit", func(phase v1.VirtualMachineInstancePhase) {
		Expect(controller.shouldSeedQEMUCapabilities(nonRootVMI(phase))).To(BeFalse())
	},
		Entry("pending", v1.Pending),
		Entry("scheduling", v1.Scheduling),
		Entry("succeeded", v1.Succeeded),
		Entry("failed", v1.Failed),
	)

	It("skips a root launcher, whose libvirt uses a different cache directory", func() {
		vmi := nonRootVMI(v1.Scheduled)
		vmi.Status.RuntimeUser = 0
		Expect(controller.shouldSeedQEMUCapabilities(vmi)).To(BeFalse())
	})

	It("skips every VMI when emulation is allowed, since the launcher has no /dev/kvm", func() {
		emulating := controllerWithEmulation(true)
		Expect(emulating.shouldSeedQEMUCapabilities(nonRootVMI(v1.Scheduled))).To(BeFalse())
	})
})

var _ = Describe("copyQEMUCapabilities", func() {
	var (
		ctrl       *gomock.Controller
		detector   *isolation.MockPodIsolationDetector
		controller *BaseController
	)

	BeforeEach(func() {
		ctrl = gomock.NewController(GinkgoT())
		detector = isolation.NewMockPodIsolationDetector(ctrl)
		config, _, _ := testutils.NewFakeClusterConfigUsingKVConfig(&v1.KubeVirtConfiguration{})
		controller = &BaseController{
			host:                 "node01",
			clusterConfig:        config,
			podIsolationDetector: detector,
		}
	})

	vmiInPhase := func(phase v1.VirtualMachineInstancePhase) *v1.VirtualMachineInstance {
		return &v1.VirtualMachineInstance{
			Status: v1.VirtualMachineInstanceStatus{Phase: phase, RuntimeUser: 107},
		}
	}

	It("does not touch the launcher for a VMI that cannot benefit", func() {
		// Detect() dials the launcher socket and walks /proc. Not calling it
		// is the whole point of the gate.
		detector.EXPECT().Detect(gomock.Any()).Times(0)

		controller.copyQEMUCapabilities(vmiInPhase(v1.Running))
	})

	It("gives up quietly when the launcher cannot be detected", func() {
		detector.EXPECT().Detect(gomock.Any()).Return(nil, errors.New("no socket"))

		// Seeding the cache is an optimization and must never disturb the sync.
		Expect(func() { controller.copyQEMUCapabilities(vmiInPhase(v1.Scheduled)) }).ToNot(Panic())
	})

	It("gives up quietly when the mount root cannot be resolved", func() {
		result := isolation.NewMockIsolationResult(ctrl)
		result.EXPECT().MountRoot().Return(nil, errors.New("gone"))
		detector.EXPECT().Detect(gomock.Any()).Return(result, nil)

		Expect(func() { controller.copyQEMUCapabilities(vmiInPhase(v1.Scheduled)) }).ToNot(Panic())
	})
})
