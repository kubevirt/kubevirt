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

package storage

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
	"k8s.io/apimachinery/pkg/util/sets"
	v1 "kubevirt.io/api/core/v1"
	"kubevirt.io/client-go/log"
	"libvirt.org/go/libvirt"

	osdisk "kubevirt.io/kubevirt/pkg/os/disk"
	"kubevirt.io/kubevirt/pkg/storage/cbt"
	"kubevirt.io/kubevirt/pkg/storage/volumepath"
	"kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap/api"
	convertertypes "kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap/converter/types"
)

const (
	overlayClusterSize = 1 << 18 // 256KiB
	stdioFdCount       = 3
)

func DiskHasDataStore(disk *api.Disk) bool {
	return disk != nil && disk.Source.DataStore != nil
}

func IsChangedBlockTrackingEnabled(vmi *v1.VirtualMachineInstance) bool {
	return cbt.CompareCBTState(vmi.Status.ChangedBlockTracking, v1.ChangedBlockTrackingEnabled)
}

func shouldCreateQCOW2Overlay(vmi *v1.VirtualMachineInstance, isHotplug bool, hotplugPhase v1.VolumePhase) bool {
	if cbt.CBTStateInitializing(vmi.Status.ChangedBlockTracking) {
		return true
	}

	if !IsChangedBlockTrackingEnabled(vmi) {
		return false
	}

	// For hotplug volumes with CBT enabled, only create overlay when mounted but not yet in domain.
	// Once VolumeReady, the volume is in the domain and the overlay was already created.
	return isHotplug && hotplugPhase == v1.HotplugVolumeMounted
}

var CreateQCOW2Overlay = createQCOW2Overlay

// XXX: Use keep_data_file once QEMU 11 lands.
func createQCOW2Overlay(overlayPath, imagePath string) error {
	if fi, err := os.Lstat(overlayPath); err == nil {
		if !fi.Mode().IsRegular() {
			return fmt.Errorf("QCOW2 overlay %s is not a regular file", overlayPath)
		}
		log.Log.V(3).Infof("overlay %s already exists", overlayPath)
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("failed to check QCOW2 overlay %s existence: %w", overlayPath, err)
	}

	info, err := osdisk.GetRawDiskInfo(imagePath)
	if err != nil {
		return fmt.Errorf("failed to get image info for image %q: %w", imagePath, err)
	}

	fd, err := unix.MemfdCreate("cbt-scratch", unix.MFD_CLOEXEC)
	if err != nil {
		return fmt.Errorf("failed to create scratch data file: %w", err)
	}
	scratch := os.NewFile(uintptr(fd), "cbt-scratch")
	defer scratch.Close()

	// #nosec G301: qemu traverses the directory to reach the overlay.
	if err := os.MkdirAll(filepath.Dir(overlayPath), 0o755); err != nil {
		return fmt.Errorf("failed to create QCOW2 overlay directory for %s: %w", overlayPath, err)
	}

	tmpOverlay := overlayPath + ".tmp"
	if err := os.Remove(tmpOverlay); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("failed to remove stale QCOW2 overlay %s: %w", tmpOverlay, err)
	}
	// #nosec G302: the overlay is shared between virt-launcher and qemu.
	tmp, err := os.OpenFile(tmpOverlay, os.O_RDWR|os.O_CREATE|os.O_EXCL|unix.O_NOFOLLOW, 0o644)
	if err != nil {
		return fmt.Errorf("failed to create QCOW2 overlay %s: %w", tmpOverlay, err)
	}
	defer os.Remove(tmpOverlay)
	defer tmp.Close()

	var extraFiles []*os.File
	extraFiles = append(extraFiles, scratch)
	scratchPath := fmt.Sprintf("/proc/self/fd/%d", stdioFdCount+len(extraFiles)-1)
	extraFiles = append(extraFiles, tmp)
	tmpPath := fmt.Sprintf("/proc/self/fd/%d", stdioFdCount+len(extraFiles)-1)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if _, err := osdisk.QEMUImg(ctx, extraFiles, "create", "-f", "qcow2",
		"-o", fmt.Sprintf("data_file=%s,data_file_raw=on,cluster_size=%d", scratchPath, overlayClusterSize),
		tmpPath, strconv.FormatInt(info.VirtualSize, 10)); err != nil {
		return err
	}
	if _, err := osdisk.QEMUImg(ctx, extraFiles, "amend", "-f", "qcow2", "-o", "data_file="+imagePath, tmpPath); err != nil {
		return err
	}
	if err := os.Rename(tmpOverlay, overlayPath); err != nil {
		return fmt.Errorf("failed to move QCOW2 overlay into place at %s: %w", overlayPath, err)
	}

	log.Log.Infof("QCOW2 overlay %s created successfully", overlayPath)
	return nil
}

func DeleteQCOW2Overlay(disk api.Disk) error {
	if !DiskHasDataStore(&disk) || disk.Source.File == "" {
		return nil
	}
	target := disk.Source.File
	if err := os.Remove(target); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("failed to delete QCOW2 overlay %s: %w", target, err)
	}
	log.Log.Infof("QCOW2 overlay %s deleted", target)
	return nil
}

func isOverlayUsable(info *osdisk.DiskInfo) bool {
	qcow2 := info.FormatSpecific.Data
	return info.Format == "qcow2" && !qcow2.Corrupt && !slices.ContainsFunc(qcow2.Bitmaps, osdisk.Bitmap.InUse)
}

// deleteUnusableOverlay must only run while QEMU is down, since every bitmap
// of an open overlay is in use.
func deleteUnusableOverlay(overlayPath string) error {
	if _, err := os.Lstat(overlayPath); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	info, err := osdisk.GetDiskInfo(overlayPath)
	if err != nil {
		return fmt.Errorf("failed to inspect QCOW2 overlay %s: %w", overlayPath, err)
	}
	if isOverlayUsable(info) {
		return nil
	}
	if err := os.Remove(overlayPath); err != nil {
		return fmt.Errorf("failed to delete unusable QCOW2 overlay %s: %w", overlayPath, err)
	}
	log.Log.Infof("Deleted QCOW2 overlay %s, which was corrupt or had inconsistent bitmaps", overlayPath)
	return nil
}

// CleanupChangedBlockTrackingOverlays removes all QCOW2 overlays under the CBT
// directory when CBT is not active on the VMI. Used after CBT disable when the
// backend PVC is retained (e.g. TPM/EFI). Disabled is the common case and may
// run on every SyncVMI until the directory is empty; nil/Undefined are effectively
// no-ops when no overlays exist.
//
// domainSpec is the live domain after syncDisks. If any disk source under the
// CBT dir is still referenced, wipe is skipped (not an error) so SyncVMI cannot
// wedge on a state-machine bug that cleared VMI CBT status while QEMU still has
// overlays open. Orphans are retried on a later SyncVMI once the domain no
// longer references them.
func CleanupChangedBlockTrackingOverlays(vmi *v1.VirtualMachineInstance, domainSpec *api.DomainSpec) error {
	// Defensive: callers already gate on !HasCBTStateEnabled; keep the guard so
	// this helper stays safe if invoked alone.
	if cbt.HasCBTStateEnabled(vmi.Status.ChangedBlockTracking) {
		return nil
	}
	cbtDir := cbt.PathForCBT(vmi)
	if liveDomainReferencesCBTOverlays(domainSpec, cbtDir) {
		log.Log.Object(vmi).Warningf("skipping CBT overlay cleanup: live domain still references paths under %s", cbtDir)
		return nil
	}
	return reconcileQCOW2OverlaysInDir(cbtDir, nil)
}

// ReconcileChangedBlockTrackingOverlays is a GC pass for overlays whose volumes
// are no longer on the VMI. Hot-unplug deletes the matching overlay via
// DeleteQCOW2Overlay during syncDisks; this reconciler catches orphans that miss
// that path (removes files and directories). Must run after disk detach
// so QEMU is not still referencing a path that is about to be unlinked.
//
// The keep-set combines:
//  1. Paths from GetQCOW2OverlayPath for each eligible volume (whatever layout
//     that helper currently uses), and
//  2. Disk source paths under the CBT dir still referenced by the live domain.
//
// The live-domain set matters across launcher upgrades / migrations: the running
// domain may still use an older overlay layout than this launcher would compute
// (see #19404 / #19409). Never unlink a file QEMU still has open.
//
// domainSpec must reflect the domain after syncDisks (re-read), not the pre-detach
// snapshot — otherwise GC would keep overlays for disks that were just detached.
func ReconcileChangedBlockTrackingOverlays(vmi *v1.VirtualMachineInstance, domainSpec *api.DomainSpec) error {
	cbtDir, desiredPaths := buildCBTOverlayKeepPaths(vmi, domainSpec)
	return reconcileQCOW2OverlaysInDir(cbtDir, desiredPaths)
}

// buildCBTOverlayKeepPaths returns the CBT directory and the set of overlay
// paths that must not be deleted: eligible VMI volumes plus any live-domain
// disk sources still under that directory.
func buildCBTOverlayKeepPaths(vmi *v1.VirtualMachineInstance, domainSpec *api.DomainSpec) (string, sets.Set[string]) {
	cbtDir := cbt.PathForCBT(vmi)
	desiredPaths := sets.New[string]()
	for _, volume := range vmi.Spec.Volumes {
		if !cbt.IsCBTEligibleVolume(&volume, vmi.Spec.Domain.Devices.Disks) {
			continue
		}
		desiredPaths.Insert(cbt.GetQCOW2OverlayPath(vmi, &volume))
	}
	addLiveDomainCBTOverlayPaths(desiredPaths, cbtDir, domainSpec)
	return cbtDir, desiredPaths
}

// addLiveDomainCBTOverlayPaths keeps any disk Source.File under cbtDir that the
// live domain still references, so GC cannot unlink an overlay QEMU has open.
func addLiveDomainCBTOverlayPaths(desiredPaths sets.Set[string], cbtDir string, domainSpec *api.DomainSpec) {
	if domainSpec == nil || desiredPaths == nil {
		return
	}
	for _, disk := range domainSpec.Devices.Disks {
		path := disk.Source.File
		if path == "" || !isPathUnderDir(path, cbtDir) {
			continue
		}
		desiredPaths.Insert(path)
	}
}

func liveDomainReferencesCBTOverlays(domainSpec *api.DomainSpec, cbtDir string) bool {
	if domainSpec == nil {
		return false
	}
	for _, disk := range domainSpec.Devices.Disks {
		if path := disk.Source.File; path != "" && isPathUnderDir(path, cbtDir) {
			return true
		}
	}
	return false
}

func isPathUnderDir(path, dir string) bool {
	cleanPath := filepath.Clean(path)
	cleanDir := filepath.Clean(dir)
	rel, err := filepath.Rel(cleanDir, cleanPath)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func withAncestorsUnder(paths sets.Set[string], root string) sets.Set[string] {
	result := sets.New[string]()
	for path := range paths {
		for path = filepath.Clean(path); path != root && isPathUnderDir(path, root); path = filepath.Dir(path) {
			result.Insert(path)
		}
	}
	return result
}

func reconcileQCOW2OverlaysInDir(cbtDir string, desiredPaths sets.Set[string]) error {
	cbtDir = filepath.Clean(cbtDir)
	keep := withAncestorsUnder(desiredPaths, cbtDir)
	return filepath.WalkDir(cbtDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return err
		}
		if path == cbtDir || keep.Has(path) {
			return nil
		}
		// Safe after domain detach since guest data lives in the raw data_file, not this metadata overlay.
		if err := os.RemoveAll(path); err != nil {
			return fmt.Errorf("failed to delete orphaned CBT path %s: %w", path, err)
		}
		log.Log.Infof("CBT path %s deleted (volume no longer in CBT set)", path)
		if d.IsDir() {
			return filepath.SkipDir
		}
		return nil
	})
}

func ChangedBlockTrackingOverlayPaths(vmi *v1.VirtualMachineInstance) map[string]string {
	paths := make(map[string]string)
	for _, volume := range vmi.Spec.Volumes {
		if cbt.IsCBTEligibleVolume(&volume, vmi.Spec.Domain.Devices.Disks) {
			paths[volume.Name] = cbt.GetQCOW2OverlayPath(vmi, &volume)
		}
	}
	return paths
}

// PrepareChangedBlockTrackingOverlays creates the missing overlays. When the VM is
// about to start it also replaces the unusable ones.
func PrepareChangedBlockTrackingOverlays(vmi *v1.VirtualMachineInstance, c *convertertypes.ConverterContext, domState libvirt.DomainState) error {
	// Not cli.IsDown, since QEMU still has the overlays open while the domain shuts down.
	aboutToStart := !vmi.IsRunning() && !vmi.IsFinal() && domState == libvirt.DOMAIN_SHUTOFF
	for _, volume := range vmi.Spec.Volumes {
		if !cbt.IsCBTEligibleVolume(&volume, vmi.Spec.Domain.Devices.Disks) {
			continue
		}

		hotplugStatus, isHotplug := c.HotplugVolumes[volume.Name]
		isBlock := c.IsBlockPVC[volume.Name] || c.IsBlockDV[volume.Name]
		imagePath := volumepath.Image(volume.Name, isBlock, isHotplug)
		overlayPath := cbt.GetQCOW2OverlayPath(vmi, &volume)

		if aboutToStart {
			if err := deleteUnusableOverlay(overlayPath); err != nil {
				return err
			}
		}

		if !aboutToStart && !shouldCreateQCOW2Overlay(vmi, isHotplug, hotplugStatus.Phase) {
			continue
		}

		if err := CreateQCOW2Overlay(overlayPath, imagePath); err != nil {
			return err
		}
	}
	return nil
}
