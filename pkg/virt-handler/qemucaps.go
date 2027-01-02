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
	"io"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"

	v1 "kubevirt.io/api/core/v1"
	"kubevirt.io/client-go/log"

	diskutils "kubevirt.io/kubevirt/pkg/ephemeral-disk-utils"
	"kubevirt.io/kubevirt/pkg/safepath"
	"kubevirt.io/kubevirt/pkg/vmitrait"
)

const (
	// The node-labeller init container probes QEMU once when virt-handler
	// starts and leaves the libvirt capability cache here. virt-handler
	// already mounts this host path; launchers never do. A cache a launcher
	// could write would let one pod decide what the next VM trusts.
	qemuCapsSourceDir = "/var/lib/kubevirt-node-labeller/qemu-capabilities"

	// Where the non-root libvirt in virt-launcher looks the cache up.
	// XDG_CACHE_HOME is /var/run/kubevirt-private, so libvirt's cacheDir is
	// $XDG_CACHE_HOME/libvirt/qemu/cache and the capability cache lives in its
	// "capabilities" subdirectory.
	//
	// virtqemud creates this whole path itself, as the launcher user and with
	// the pod's SELinux category, before its socket is up:
	//   qemuStateInitialize -> g_mkdir_with_parents(cfg->cacheDir)
	//   virQEMUCapsCacheNew -> virFileCacheNew -> g_mkdir_with_parents(dir)
	// virt-handler must therefore never create a directory here. A directory
	// owned by root would stop libvirt from replacing a cache entry it
	// rejects, and virFileCacheNewData discards freshly probed capabilities
	// when it cannot save them, which turns a stale cache into a failed
	// domain define instead of a re-probe.
	qemuCapsTargetDir = "var/run/kubevirt-private/libvirt/qemu/cache/capabilities"

	selinuxXattr = "security.selinux"

	// Capability caches are tens of kilobytes. The source is writable by root
	// on the host only, but there is no reason to read an arbitrary amount of
	// it into memory.
	qemuCapsMaxFileSize = 4 << 20
)

// Injected in tests. Labels are set on a descriptor we just created rather
// than on a path, so there is nothing for the launcher to swap underneath us.
var fsetxattr = unix.Fsetxattr

// copyQEMUCapabilities gives this launcher its own copy of the QEMU capability
// cache that the node-labeller already produced, so libvirt does not repeat
// the probe on the first DomainDefineXML.
//
// Nothing here is allowed to be fatal. Without the cache libvirt probes QEMU
// itself, which is exactly what every launcher did before this existed.
func (c *BaseController) copyQEMUCapabilities(vmi *v1.VirtualMachineInstance) {
	if !c.shouldSeedQEMUCapabilities(vmi) {
		return
	}

	iso, err := c.podIsolationDetector.Detect(vmi)
	if err != nil {
		log.Log.Object(vmi).Reason(err).V(4).Info("qemu capability cache skipped, launcher is not detectable")
		return
	}
	launcherRoot, err := iso.MountRoot()
	if err != nil {
		log.Log.Object(vmi).Reason(err).V(4).Info("qemu capability cache skipped, launcher mount root is not reachable")
		return
	}

	label, err := launcherFileLabel(launcherRoot)
	if err != nil {
		log.Log.Object(vmi).Reason(err).V(2).Info("qemu capability cache skipped, the launcher SELinux label is unknown")
		return
	}

	copied, err := seedQEMUCapabilities(qemuCapsSourceDir, launcherRoot, label)
	if err != nil {
		log.Log.Object(vmi).Reason(err).V(2).Info("qemu capability cache not seeded, libvirt will probe qemu itself")
		return
	}
	if copied > 0 {
		log.Log.Object(vmi).V(2).Infof("seeded %d qemu capability cache file(s) into the launcher", copied)
	}
}

// shouldSeedQEMUCapabilities keeps the work off the steady-state sync path.
// Detect() dials the launcher socket and walks /proc, which is far too
// expensive to repeat on every reconcile of every VMI on the node.
func (c *BaseController) shouldSeedQEMUCapabilities(vmi *v1.VirtualMachineInstance) bool {
	// A root launcher runs libvirt privileged, and privileged libvirt ignores
	// XDG_CACHE_HOME and looks under /var/cache/libvirt/qemu instead.
	if !vmitrait.IsNonRoot(vmi) {
		return false
	}

	// With emulation the launcher does not request the hypervisor device, so
	// it has no /dev/kvm. The node-labeller probed with one, so
	// virQEMUCapsIsValid rejects the cache on every lookup. Correct, since
	// libvirt then probes for itself, but never useful.
	if c.clusterConfig.AllowEmulation() {
		return false
	}

	switch vmi.Status.Phase {
	case v1.Scheduled:
		// The domain has not been defined yet, the only point where the cache
		// can still save a probe.
		return true
	case v1.Running:
		// A migration target defines the domain on this node while the VMI is
		// already Running on the source.
		migration := vmi.Status.MigrationState
		return migration != nil && !migration.Completed && migration.TargetNode == c.host
	default:
		return false
	}
}

// seedQEMUCapabilities installs every capability cache file from sourceDir
// that the launcher does not already have. It returns the number of files
// installed. An empty label means the node does not use SELinux.
func seedQEMUCapabilities(sourceDir string, launcherRoot *safepath.Path, label string) (int, error) {
	names, err := qemuCapsXMLFiles(sourceDir)
	if err != nil || len(names) == 0 {
		return 0, err
	}

	// Resolved against the launcher root as if it were a chroot, so a symlink
	// planted by the launcher cannot point virt-handler at a host path.
	capsDir, err := launcherRoot.AppendAndResolveWithRelativeRoot(qemuCapsTargetDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			// virtqemud has not initialized the qemu driver yet. We are early,
			// not broken; a later reconcile will find the directory.
			return 0, nil
		}
		return 0, err
	}

	copied := 0
	for _, name := range names {
		switch _, err := safepath.JoinNoFollow(capsDir, name); {
		case err == nil:
			// libvirt, or an earlier reconcile, already put this one there.
			continue
		case !errors.Is(err, os.ErrNotExist):
			return copied, err
		}

		content, err := readCapsFile(filepath.Join(sourceDir, name))
		if err != nil {
			return copied, err
		}
		if err := installCapsFile(content, capsDir, name, label); err != nil {
			return copied, fmt.Errorf("installing %s: %w", name, err)
		}
		copied++
	}
	return copied, nil
}

// installCapsFile writes one cache file into the launcher's capability
// directory. The file is staged under a temporary name and renamed into place,
// so libvirt either finds the previous state or a complete file, never a
// partial one. rename() does not follow a symlink at the destination, and the
// staging file is created with O_EXCL, so neither step can be redirected.
func installCapsFile(content []byte, capsDir *safepath.Path, name, label string) error {
	dir, err := safepath.OpenAtNoFollow(capsDir)
	if err != nil {
		return err
	}
	defer dir.Close()
	safeDir := dir.SafePath()

	tmp, err := os.CreateTemp(safeDir, "."+name+".tmp")
	if err != nil {
		return err
	}
	tmpName := filepath.Base(tmp.Name())
	committed := false
	defer func() {
		_ = tmp.Close()
		if !committed {
			_ = os.Remove(filepath.Join(safeDir, tmpName))
		}
	}()

	if _, err := tmp.Write(content); err != nil {
		return err
	}
	if err := tmp.Chmod(0o644); err != nil {
		return err
	}

	// libvirt reads this file as the launcher user, and replaces it in place
	// once it decides the entry is stale. Both need the launcher's ownership
	// and SELinux category. Without them a rejected cache is not a re-probe,
	// it is a failed domain define.
	tmpPath, err := safepath.JoinNoFollow(capsDir, tmpName)
	if err != nil {
		return err
	}
	if err := diskutils.DefaultOwnershipManager.SetFileOwnership(tmpPath); err != nil {
		return err
	}
	if label != "" {
		if err := fsetxattr(int(tmp.Fd()), selinuxXattr, []byte(label), 0); err != nil {
			return fmt.Errorf("failed to set the SELinux label %q: %w", label, err)
		}
	}

	if err := os.Rename(filepath.Join(safeDir, tmpName), filepath.Join(safeDir, name)); err != nil {
		return err
	}
	committed = true
	return nil
}

// launcherFileLabel returns the SELinux label that a file has to carry for
// this launcher to read and write it. It is taken from the pod's own root, so
// it follows whatever type and category the runtime assigned, including a
// custom SELinuxLauncherType. An empty label means SELinux is not in use.
func launcherFileLabel(launcherRoot *safepath.Path) (string, error) {
	raw, err := safepath.GetxattrNoFollow(launcherRoot, selinuxXattr)
	if err != nil {
		if errors.Is(err, unix.ENODATA) || errors.Is(err, unix.EOPNOTSUPP) {
			return "", nil
		}
		return "", err
	}
	return strings.Trim(string(raw), "\x00\n "), nil
}

func qemuCapsXMLFiles(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		name := entry.Name()
		if !entry.Type().IsRegular() || filepath.Ext(name) != ".xml" || strings.HasPrefix(name, ".") {
			continue
		}
		names = append(names, name)
	}
	return names, nil
}

func readCapsFile(path string) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()

	content, err := io.ReadAll(io.LimitReader(file, qemuCapsMaxFileSize+1))
	if err != nil {
		return nil, err
	}
	if len(content) > qemuCapsMaxFileSize {
		return nil, fmt.Errorf("%s is larger than %d bytes, which is not a qemu capability cache", path, qemuCapsMaxFileSize)
	}
	return content, nil
}
