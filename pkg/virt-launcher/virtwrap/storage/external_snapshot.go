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
	"encoding/xml"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"time"

	"libvirt.org/go/libvirt"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	v1 "kubevirt.io/api/core/v1"
	"kubevirt.io/client-go/log"

	hotplugdisk "kubevirt.io/kubevirt/pkg/storage/hotplug-disk"
	storagetypes "kubevirt.io/kubevirt/pkg/storage/types"
	"kubevirt.io/kubevirt/pkg/storage/utilityvolume"
	"kubevirt.io/kubevirt/pkg/virt-launcher/metadata"
	"kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap/api"
	"kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap/cli"
	"kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap/util"
)

const (
	overlayFilePrefix = "ovl-"
	overlayFileSuffix = ".qcow2"
	// appended to the name of an overlay for its pivot, so crash recovery ignores it
	retiredOverlaySuffix = ".retired"

	snapshotDiskExternal = "external"
	snapshotDiskSkipped  = "no"

	externalSnapshotFreezeTimeout = 10 * time.Second

	// appended to quiesce failures, which reach the user as vmSnapshot.status.error
	quiesceHint = "; snapshot with the Direct mode for a crash consistent snapshot"

	// what <mirror> reports when the commit has drained the overlay and can pivot
	mirrorReady = "yes"

	// sized so a slow waiter never blocks the libvirt event loop
	blockJobEventBuffer = 16

	// how full the volume gets before the overlays are committed unasked. The
	// headroom lets the commit drain what the guest writes while it runs
	overlayUsageThresholdPercent = 70
	// short enough that the volume cannot fill between two measurements
	overlayUsagePollInterval = 10 * time.Second
)

// Timings of a block commit, variables so that tests can shorten them
var (
	// how long a commit runs before the guest is paused to help it converge
	commitConvergenceGracePeriod = 4 * time.Minute
	// the whole budget for one disk, the pause included
	commitReadyTimeout = 5 * time.Minute
	// the event subscription is volatile and lost on a libvirt reconnect, so
	// readiness is also polled
	commitReadyPollInterval = 15 * time.Second
	// how long the guest stays paused before the overlay message reports it
	longPauseThreshold = 5 * time.Second
)

// OverlaysActive reports whether the domain's disks are on snapshot overlays
func OverlaysActive(metadataCache *metadata.Cache) bool {
	overlay, _ := metadataCache.SnapshotOverlay.Load()
	return overlay.Phase != "" && overlay.Phase != api.SnapshotOverlaySnapshotFailed && overlay.Phase != api.SnapshotOverlayCommitted
}

// ExternalSnapshot redirects the disks of volumes to qcow2 overlays under
// overlayDir in a single libvirt transaction. It returns once libvirt accepts the
// transaction and reports the result through the domain metadata cache. Idempotent.
func (m *StorageManager) ExternalSnapshot(vmi *v1.VirtualMachineInstance, overlayDir string, volumes []string) error {
	if m.snapshotShutdownRequested() {
		return fmt.Errorf("cannot create snapshot overlays during graceful shutdown")
	}
	if m.MigrationInProgress() {
		return fmt.Errorf("failed to take an external snapshot, VMI is currently during migration")
	}

	reference, err := expectedOverlayReference(vmi, overlayDir)
	if err != nil {
		return err
	}
	if phase := m.claimSnapshotOverlay(*reference); phase != "" {
		log.Log.Object(vmi).Infof("Not taking an external snapshot, the overlays are in phase %s", phase)
		return nil
	}

	go m.runExternalSnapshot(vmi, overlayDir, volumes)
	return nil
}

// CommitSnapshot starts a live block commit of the overlays under overlayDir
// back into their base images. It returns once the commit has started and
// reports completion through the domain metadata cache. Idempotent.
func (m *StorageManager) CommitSnapshot(vmi *v1.VirtualMachineInstance, overlayDir string) error {
	if m.snapshotShutdownRequested() {
		return fmt.Errorf("snapshot overlay commit is managed by graceful shutdown")
	}
	return m.commitSnapshot(vmi, overlayDir, "")
}

// OverlaysCommitting reports whether a block commit is running. It owns any
// pause of the guest until it finishes.
func OverlaysCommitting(metadataCache *metadata.Cache) bool {
	overlay, _ := metadataCache.SnapshotOverlay.Load()
	return overlay.Phase == api.SnapshotOverlayCommitting
}

// CommitOverlaysBeforeShutdown starts or joins the block commit before ACPI and
// reports whether the shutdown has to wait for it. virt-handler enforces the
// existing grace period meanwhile.
func (m *StorageManager) CommitOverlaysBeforeShutdown(vmi *v1.VirtualMachineInstance) bool {
	if !OverlaysActive(m.metadataCache) {
		return false
	}
	firstAttempt := false
	m.metadataCache.GracePeriod.WithSafeBlock(func(grace *api.GracePeriodMetadata, _ bool) {
		if grace.DeletionTimestamp == nil {
			now := metav1.Now()
			grace.DeletionTimestamp = &now
			firstAttempt = true
		}
	})
	overlay, _ := m.metadataCache.SnapshotOverlay.Load()
	if overlay.Phase == api.SnapshotOverlayCommitFailed && !firstAttempt {
		return false
	}
	switch overlay.Phase {
	case api.SnapshotOverlayReady, api.SnapshotOverlayCommitFailed:
		if err := m.commitSnapshot(vmi, overlayScratchDir(vmi), "committing overlays before graceful shutdown"); err != nil {
			log.Log.Object(vmi).Reason(err).Warning("Continuing shutdown after snapshot overlay commit could not start")
			return false
		}
	}
	return true
}

func (m *StorageManager) snapshotShutdownRequested() bool {
	grace, _ := m.metadataCache.GracePeriod.Load()
	return grace.DeletionTimestamp != nil || (grace.MarkedForGracefulShutdown != nil && *grace.MarkedForGracefulShutdown)
}

// commitSnapshot is CommitSnapshot with a reason, for an unrequested commit
func (m *StorageManager) commitSnapshot(vmi *v1.VirtualMachineInstance, overlayDir, reason string) error {
	if m.MigrationInProgress() {
		return fmt.Errorf("failed to commit the snapshot overlays, VMI is currently during migration")
	}

	reference, err := expectedOverlayReference(vmi, overlayDir)
	if err != nil {
		return err
	}
	claimed, phase, err := m.claimSnapshotCommit(*reference, reason)
	if err != nil {
		return err
	}
	if !claimed {
		log.Log.Object(vmi).Infof("Not committing the snapshot overlays, they are in phase %q", phase)
		return nil
	}

	go m.runCommitSnapshot(vmi, overlayDir)
	return nil
}

// claimSnapshotCommit atomically claims the commit. Returns false and the phase
// that refused it when the overlays are not in a committable state.
func (m *StorageManager) claimSnapshotCommit(reference storagetypes.SnapshotOverlayReference, message string) (claimed bool, refusedBy api.SnapshotOverlayPhase, err error) {
	m.metadataCache.SnapshotOverlay.WithSafeBlock(func(overlay *api.SnapshotOverlayMetadata, _ bool) {
		if overlay.ContentUID != reference.ContentUID || overlay.ScratchPVCUID != reference.ScratchPVCUID {
			err = fmt.Errorf("snapshot commit reference does not match the active transaction")
			return
		}
		switch overlay.Phase {
		case api.SnapshotOverlayReady, api.SnapshotOverlayCommitFailed:
			overlay.Phase = api.SnapshotOverlayCommitting
			overlay.Message = message
			claimed = true
		default:
			refusedBy = overlay.Phase
		}
	})
	return claimed, refusedBy, err
}

func (m *StorageManager) runCommitSnapshot(vmi *v1.VirtualMachineInstance, overlayDir string) {
	domName := api.VMINamespaceKeyFunc(vmi)
	dom, err := m.virConn.LookupDomainByName(domName)
	if err != nil || dom == nil {
		m.failCommitSnapshot(vmi, fmt.Errorf("failed to look up domain %s: %v", domName, err))
		return
	}
	defer dom.Free()

	if err := m.commitAllDisks(vmi, dom, overlayDir); err != nil {
		m.failCommitSnapshot(vmi, err)
		return
	}

	if err := verifyAllDisksOnBase(dom, overlayDir); err != nil {
		m.failCommitSnapshot(vmi, err)
		return
	}

	m.setSnapshotOverlayPhase(api.SnapshotOverlayCommitted, "")
	log.Log.Object(vmi).Info("Snapshot overlays committed, all snapshottable disks are back on their base images")
}

// commitAllDisks commits one disk at a time. Parallel jobs compete for the
// bandwidth the guest is dirtying the overlays with.
func (m *StorageManager) commitAllDisks(vmi *v1.VirtualMachineInstance, dom cli.VirDomain, overlayDir string) error {
	disks, err := overlaidDisks(dom, overlayDir)
	if err != nil {
		return err
	}

	events, err := subscribeBlockJobEvents(m.virConn)
	if err != nil {
		return err
	}
	defer events.close(vmi)

	for _, disk := range disks {
		if err := m.commitDisk(vmi, dom, disk, overlayDir, events.events); err != nil {
			return err
		}
	}
	return nil
}

func (m *StorageManager) commitDisk(vmi *v1.VirtualMachineInstance, dom cli.VirDomain, disk api.Disk, overlayDir string, events <-chan libvirt.DomainEventBlockJob) error {
	target := disk.Target.Device
	if !onOverlay(disk, overlayDir) {
		log.Log.Object(vmi).V(3).Infof("Disk %s is already on its base image, nothing to commit", target)
		return removeOverlay(overlayPath(overlayDir, disk.Alias.GetName()))
	}

	running, err := blockCommitRunning(dom, target)
	if err != nil {
		return err
	}
	if running {
		log.Log.Object(vmi).Infof("Disk %s already has a block commit running, waiting for it to converge", target)
	} else if err := dom.BlockCommit(target, "", "", 0, libvirt.DOMAIN_BLOCK_COMMIT_ACTIVE); err != nil {
		return fmt.Errorf("failed to start the block commit of disk %s: %w", target, err)
	}

	// Deferred, so the guest is resumed after the pivot on the way out and on
	// every error path too: leaving it paused is worse than a failed commit.
	paused := guestPause{manager: m}
	defer paused.resume(vmi, dom)

	commitStart := time.Now()
	if err := m.waitForCommitReady(vmi, dom, target, events, &paused); err != nil {
		return err
	}
	return pivotDisk(vmi, dom, disk, overlayDir, commitStart)
}

// removeOverlay deletes an overlay, which may already be gone. Synced, since a
// crash must not bring back an overlay older than its base.
func removeOverlay(path string) error {
	if err := removeOverlayFile(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("failed to remove the overlay %s: %w", path, err)
	}
	if err := syncOverlayDir(filepath.Dir(path)); err != nil {
		return fmt.Errorf("failed to persist the removal of the overlay %s: %w", path, err)
	}
	return nil
}

// renameOverlay retires an overlay or gives it its name back. Synced, since
// crash recovery goes by the name.
func renameOverlay(from, to string) error {
	if err := renameOverlayFile(from, to); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("failed to rename the overlay %s: %w", from, err)
	}
	if err := syncOverlayDir(filepath.Dir(to)); err != nil {
		return fmt.Errorf("failed to persist the rename of the overlay %s: %w", from, err)
	}
	return nil
}

var syncOverlayDir = func(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

// waitForCommitReady blocks until the block commit of one disk has drained its
// overlay, driven by block job events with a domain XML poll as a fallback
func (m *StorageManager) waitForCommitReady(vmi *v1.VirtualMachineInstance, dom cli.VirDomain, target string, events <-chan libvirt.DomainEventBlockJob, paused *guestPause) error {
	// The job may already be ready on a retry, with no event left to come
	ready, err := blockCommitReady(dom, target)
	if err != nil {
		return err
	}
	if ready {
		return nil
	}

	start := time.Now()
	poll := time.NewTicker(commitReadyPollInterval)
	defer poll.Stop()
	forceConvergence := time.NewTimer(0)
	defer forceConvergence.Stop()
	deadline := time.NewTimer(commitReadyTimeout)
	defer deadline.Stop()

	for {
		select {
		case event := <-events:
			if event.Disk != target {
				continue
			}
			switch event.Status {
			case libvirt.DOMAIN_BLOCK_JOB_READY, libvirt.DOMAIN_BLOCK_JOB_COMPLETED:
				return nil
			case libvirt.DOMAIN_BLOCK_JOB_FAILED, libvirt.DOMAIN_BLOCK_JOB_CANCELED:
				return fmt.Errorf("the block commit of disk %s ended with status %d", target, event.Status)
			}
		case <-poll.C:
			// Skip the XML parse while the job still reports bytes outstanding
			if info, err := dom.GetBlockJobInfo(target, 0); err == nil && info != nil && info.End > 0 && info.Cur < info.End {
				log.Log.Object(vmi).Infof("The block commit of disk %s has copied %d of %d MiB after %s",
					target, info.Cur/storagetypes.MiB, info.End/storagetypes.MiB, time.Since(start).Round(time.Second))
				continue
			}

			ready, err := blockCommitReady(dom, target)
			if err != nil {
				return err
			}
			if ready {
				return nil
			}
		case <-forceConvergence.C:
			remaining := commitConvergenceGracePeriod - time.Since(start)
			if remaining > 0 && !m.snapshotShutdownRequested() {
				forceConvergence.Reset(min(remaining, time.Second))
				continue
			}
			if err := paused.pause(vmi, dom, "to converge the block commit of disk "+target); err != nil {
				return err
			}
			ready, err := blockCommitReady(dom, target)
			if err != nil || ready {
				return err
			}
		case <-deadline.C:
			return fmt.Errorf("the block commit of disk %s did not converge within %v", target, commitReadyTimeout)
		}
	}
}

// guestPause tracks whether this commit is the thing that paused the guest, so
// that a guest somebody else paused is never resumed underneath them.
type guestPause struct {
	manager *StorageManager
	paused  bool
	since   time.Time
	// restores the overlay message a long pause replaced
	stopReport func()
}

func (p *guestPause) pause(vmi *v1.VirtualMachineInstance, dom cli.VirDomain, reason string) error {
	state, _, err := dom.GetState()
	if err != nil {
		return fmt.Errorf("failed to get the state of the domain: %w", err)
	}
	if state != libvirt.DOMAIN_RUNNING {
		return nil
	}

	log.Log.Object(vmi).Infof("Pausing the guest %s", reason)
	if err := dom.Suspend(); err != nil {
		return fmt.Errorf("failed to pause the guest %s: %w", reason, err)
	}
	p.paused, p.since = true, time.Now()
	p.stopReport = p.manager.reportLongPause(reason)
	return nil
}

func (p *guestPause) resume(vmi *v1.VirtualMachineInstance, dom cli.VirDomain) {
	if !p.paused {
		return
	}
	if err := dom.Resume(); err != nil {
		log.Log.Object(vmi).Reason(err).Error("Failed to resume the guest after the block commit")
		return
	}
	p.paused = false
	p.stopReport()
	log.Log.Object(vmi).Infof("Guest resumed after the block commit, paused for %s", time.Since(p.since).Round(time.Millisecond))
}

// reportLongPause shows a pause that outlasts longPauseThreshold in the overlay
// message, from a timer since the commit itself may be stuck in the storage
func (m *StorageManager) reportLongPause(reason string) (stopReport func()) {
	var reported, resumed bool
	var message string
	timer := time.AfterFunc(longPauseThreshold, func() {
		m.metadataCache.SnapshotOverlay.WithSafeBlock(func(overlay *api.SnapshotOverlayMetadata, _ bool) {
			if !resumed {
				reported, message = true, overlay.Message
				overlay.Message = fmt.Sprintf("the guest has been paused %s for over %s", reason, longPauseThreshold)
			}
		})
	})
	return func() {
		timer.Stop()
		m.metadataCache.SnapshotOverlay.WithSafeBlock(func(overlay *api.SnapshotOverlayMetadata, _ bool) {
			resumed = true
			if reported {
				overlay.Message = message
			}
		})
	}
}

// pivotDisk switches a disk back to its base image with the guest running. The
// overlay is retired first, so a crash cannot restart the disk on a stale overlay.
func pivotDisk(vmi *v1.VirtualMachineInstance, dom cli.VirDomain, disk api.Disk, overlayDir string, commitStart time.Time) error {
	target := disk.Target.Device
	overlay := overlayPath(overlayDir, disk.Alias.GetName())
	retired := overlay + retiredOverlaySuffix
	if err := renameOverlay(overlay, retired); err != nil {
		// The rename may have happened without its sync, and the disk is still on the overlay
		if undoErr := renameOverlay(retired, overlay); undoErr != nil {
			log.Log.Object(vmi).Reason(undoErr).Errorf("Failed to give the overlay of disk %s its name back", target)
		}
		return err
	}

	// The domain says whether the disk moved, the call returning is not proof
	pivotErr := dom.BlockJobAbort(target, libvirt.DOMAIN_BLOCK_JOB_ABORT_PIVOT)
	onBase, err := diskOnBase(dom, target, overlayDir)
	if err != nil {
		return err
	}
	if !onBase {
		if err := renameOverlay(retired, overlay); err != nil {
			return err
		}
		if pivotErr == nil {
			return fmt.Errorf("disk %s is not on its base image after the pivot", target)
		}
		return fmt.Errorf("failed to pivot disk %s onto its base image: %w", target, pivotErr)
	}

	log.Log.Object(vmi).Infof("Disk %s pivoted onto its base image after %s", target, time.Since(commitStart).Round(time.Millisecond))
	return removeOverlay(retired)
}

var (
	removeOverlayFile = os.Remove
	renameOverlayFile = os.Rename
)

func (m *StorageManager) failCommitSnapshot(vmi *v1.VirtualMachineInstance, cause error) {
	log.Log.Object(vmi).Reason(cause).Error("Snapshot overlay commit failed, reporting CommitFailed")
	m.setSnapshotOverlayPhase(api.SnapshotOverlayCommitFailed, cause.Error())
}

// blockJobEventStream subscribes to block job events for one commit
type blockJobEventStream struct {
	conn           cli.Connection
	registrationID int
	events         chan libvirt.DomainEventBlockJob
}

func subscribeBlockJobEvents(conn cli.Connection) (*blockJobEventStream, error) {
	stream := &blockJobEventStream{
		conn:   conn,
		events: make(chan libvirt.DomainEventBlockJob, blockJobEventBuffer),
	}

	registrationID, err := conn.VolatileDomainEventBlockJobRegister(
		func(_ *libvirt.Connect, _ *libvirt.Domain, event *libvirt.DomainEventBlockJob) {
			// runs on the libvirt event loop, which must never block
			select {
			case stream.events <- *event:
			default:
			}
		})
	if err != nil {
		return nil, fmt.Errorf("failed to subscribe to block job events: %w", err)
	}

	stream.registrationID = registrationID
	return stream, nil
}

func (s *blockJobEventStream) close(vmi *v1.VirtualMachineInstance) {
	if err := s.conn.DomainEventDeregister(s.registrationID); err != nil {
		log.Log.Object(vmi).Reason(err).Error("Failed to unsubscribe from block job events")
	}
}

// blockCommitRunning reports whether the disk already has this commit running,
// and errors on a disk busy with a different block job
func blockCommitRunning(dom cli.VirDomain, target string) (bool, error) {
	info, err := dom.GetBlockJobInfo(target, 0)
	if err != nil {
		return false, fmt.Errorf("failed to get the block job info of disk %s: %w", target, err)
	}
	if info == nil || info.Type == libvirt.DOMAIN_BLOCK_JOB_TYPE_UNKNOWN {
		return false, nil
	}
	if info.Type != libvirt.DOMAIN_BLOCK_JOB_TYPE_ACTIVE_COMMIT {
		return false, fmt.Errorf("disk %s is busy with a block job of type %d", target, info.Type)
	}
	return true, nil
}

func blockCommitReady(dom cli.VirDomain, target string) (bool, error) {
	disk, err := domainDisk(dom, target)
	if err != nil {
		return false, err
	}
	return disk.Mirror != nil && disk.Mirror.Ready == mirrorReady, nil
}

func diskOnBase(dom cli.VirDomain, target, overlayDir string) (bool, error) {
	disk, err := domainDisk(dom, target)
	if err != nil {
		return false, err
	}
	return !onOverlay(disk, overlayDir), nil
}

func domainDisk(dom cli.VirDomain, target string) (api.Disk, error) {
	disks, err := util.GetAllDomainDisks(dom)
	if err != nil {
		return api.Disk{}, fmt.Errorf("failed to get the disks of the domain: %w", err)
	}
	for _, disk := range disks {
		if disk.Target.Device == target {
			return disk, nil
		}
	}
	return api.Disk{}, fmt.Errorf("disk %s is no longer attached to the domain", target)
}

// claimSnapshotOverlay atomically claims the snapshot transaction.
// Returns an empty phase on success, or the phase that refused the claim.
func (m *StorageManager) claimSnapshotOverlay(reference storagetypes.SnapshotOverlayReference) (refusedBy api.SnapshotOverlayPhase) {
	m.metadataCache.SnapshotOverlay.WithSafeBlock(func(overlay *api.SnapshotOverlayMetadata, _ bool) {
		switch overlay.Phase {
		case "", api.SnapshotOverlaySnapshotFailed, api.SnapshotOverlayCommitted:
			if overlay.Phase != "" && overlay.ContentUID == reference.ContentUID && overlay.ScratchPVCUID == reference.ScratchPVCUID {
				refusedBy = overlay.Phase
				return
			}
			*overlay = api.SnapshotOverlayMetadata{
				ContentUID:    reference.ContentUID,
				ScratchPVCUID: reference.ScratchPVCUID,
				Phase:         api.SnapshotOverlayPreparing,
			}
		default:
			refusedBy = overlay.Phase
		}
	})
	return refusedBy
}

func (m *StorageManager) runExternalSnapshot(vmi *v1.VirtualMachineInstance, overlayDir string, volumes []string) {
	domName := api.VMINamespaceKeyFunc(vmi)
	dom, err := m.virConn.LookupDomainByName(domName)
	if err != nil || dom == nil {
		// Without a domain observation, existing overlay state is unknown.
		m.failExternalSnapshot(vmi, api.SnapshotOverlayCommitFailed,
			fmt.Errorf("failed to look up domain %s: %v", domName, err))
		return
	}
	defer dom.Free()

	if baseVerified, err := m.takeExternalSnapshot(vmi, dom, overlayDir, volumes); err != nil {
		phase := api.SnapshotOverlaySnapshotFailed
		if !baseVerified {
			phase = m.snapshotFailurePhase(vmi, dom, overlayDir)
		}
		m.failExternalSnapshot(vmi, phase, err)
		return
	}

	m.setSnapshotOverlayPhase(api.SnapshotOverlayReady, "")
	log.Log.Object(vmi).Info("External snapshot taken, all snapshottable disks are on their overlays")

	go m.monitorOverlayUsage(vmi, overlayDir)
}

// monitorOverlayUsage commits the overlays when the scratch volume is nearly
// full. A qcow2 overlay that cannot grow pauses the guest, so the snapshot is
// sacrificed to keep it running.
func (m *StorageManager) monitorOverlayUsage(vmi *v1.VirtualMachineInstance, overlayDir string) {
	reference, err := storagetypes.GetOverlaySnapshotReference(vmi)
	if err != nil || reference == nil {
		return
	}
	ticker := time.NewTicker(m.overlayUsageInterval)
	defer ticker.Stop()

	for range ticker.C {
		if m.snapshotShutdownRequested() {
			return
		}
		overlay, _ := m.metadataCache.SnapshotOverlay.Load()
		if overlay.Phase != api.SnapshotOverlayReady ||
			overlay.ContentUID != reference.ContentUID || overlay.ScratchPVCUID != reference.ScratchPVCUID {
			return
		}

		used, err := m.overlayUsage(overlayDir)
		if err != nil {
			log.Log.Object(vmi).Reason(err).Warning("Cannot measure the overlay scratch volume")
			continue
		}

		if used < overlayUsageThresholdPercent {
			continue
		}

		reason := fmt.Sprintf("the overlay scratch volume is %d%% full, committing the overlays to keep the guest running", used)
		log.Log.Object(vmi).Warning(reason)

		if err := m.commitSnapshot(vmi, overlayDir, reason); err != nil {
			log.Log.Object(vmi).Reason(err).Error("Failed to commit the overlays of a full scratch volume")
			continue
		}
		return
	}
}

// overlayUsedPercent returns how full the volume holding the overlays is.
// Blocks reserved from the launcher count as used.
func overlayUsedPercent(overlayDir string) (int64, error) {
	var stat syscall.Statfs_t
	if err := syscall.Statfs(overlayDir, &stat); err != nil {
		return 0, fmt.Errorf("failed to statfs the overlay directory %s: %w", overlayDir, err)
	}

	if stat.Blocks == 0 {
		return 0, fmt.Errorf("the volume of the overlay directory %s reports no blocks", overlayDir)
	}

	return int64((stat.Blocks - stat.Bavail) * 100 / stat.Blocks), nil
}

func (m *StorageManager) takeExternalSnapshot(vmi *v1.VirtualMachineInstance, dom cli.VirDomain, overlayDir string, volumes []string) (baseVerified bool, err error) {
	if err := verifyOverlayDirMounted(overlayDir); err != nil {
		return false, err
	}

	disks, err := util.GetAllDomainDisks(dom)
	if err != nil {
		return false, fmt.Errorf("failed to get the disks of the domain: %w", err)
	}

	selected := snapshottableDisks(volumes, disks)
	if len(selected) == 0 {
		return false, fmt.Errorf("no snapshottable domain disks")
	}
	for _, disk := range selected {
		if onOverlay(disk, overlayDir) {
			return false, fmt.Errorf("disk %s is already on an overlay that this snapshot did not create", disk.Target.Device)
		}
	}
	// No disk is on scratch yet, so a failure from here on leaves every disk on
	// its base image. Existing overlays are still never overwritten.
	if err := emptyOverlayScratch(overlayDir); err != nil {
		return true, err
	}
	snapshotXML, err := buildSnapshotXML(vmi, disks, selected, overlayDir)
	if err != nil {
		return true, err
	}
	log.Log.Object(vmi).V(3).Infof("External snapshot XML: %s", snapshotXML)

	if err := m.createSnapshotQuiesced(vmi, dom, overlayDir, snapshotXML); err != nil {
		return false, err
	}

	return false, verifyAllDisksOnOverlay(dom, volumes, overlayDir)
}

// createSnapshotQuiesced freezes the guest, creates the external snapshot,
// and thaws
func (m *StorageManager) createSnapshotQuiesced(vmi *v1.VirtualMachineInstance, dom cli.VirDomain, overlayDir, snapshotXML string) error {
	quiesceStart := time.Now()
	if err := m.freezeForSnapshot(vmi, dom); err != nil {
		return err
	}
	frozenAt := time.Now()
	log.Log.Object(vmi).Infof("Guest filesystems frozen for the external snapshot, quiescing took %s", frozenAt.Sub(quiesceStart))

	defer func() {
		if err := m.UnfreezeVMI(vmi); err != nil {
			log.Log.Object(vmi).Reason(err).Error("Failed to thaw the guest filesystems after the external snapshot")
			go m.scheduleSafetyVMIUnfreeze(vmi, externalSnapshotFreezeTimeout)
			return
		}
		log.Log.Object(vmi).Infof("Guest filesystems thawed, frozen for %s", time.Since(frozenAt))
	}()
	thawTimer := time.AfterFunc(externalSnapshotFreezeTimeout, func() {
		if err := m.UnfreezeVMI(vmi); err != nil {
			log.Log.Object(vmi).Reason(err).Error("External snapshot safety thaw failed")
		}
	})
	defer thawTimer.Stop()

	if err := verifyOverlayDirMounted(overlayDir); err != nil {
		return err
	}
	if m.snapshotShutdownRequested() {
		return fmt.Errorf("cannot create snapshot overlays during graceful shutdown")
	}
	snapshot, err := dom.CreateSnapshotXML(snapshotXML,
		libvirt.DOMAIN_SNAPSHOT_CREATE_DISK_ONLY|
			libvirt.DOMAIN_SNAPSHOT_CREATE_ATOMIC|
			libvirt.DOMAIN_SNAPSHOT_CREATE_NO_METADATA)
	if err != nil {
		return fmt.Errorf("failed to create the external snapshot: %w", err)
	}
	if snapshot != nil {
		snapshot.Free()
	}
	if time.Since(quiesceStart) >= externalSnapshotFreezeTimeout {
		return fmt.Errorf("external snapshot exceeded its guest filesystem freeze timeout")
	}
	return nil
}

// freezeForSnapshot freezes the guest filesystems via the guest agent
func (m *StorageManager) freezeForSnapshot(vmi *v1.VirtualMachineInstance, dom cli.VirDomain) error {
	state, _, err := dom.GetState()
	if err != nil {
		return fmt.Errorf("failed to get the state of the domain: %w", err)
	}
	if state == libvirt.DOMAIN_PAUSED {
		return fmt.Errorf("cannot take an external snapshot of a paused domain, its filesystems cannot be quiesced" + quiesceHint)
	}
	if err := m.FreezeVMI(vmi, 0); err != nil {
		return fmt.Errorf("failed to freeze the guest filesystems, which an external snapshot requires: %w"+quiesceHint, err)
	}
	return nil
}

// snapshotFailurePhase returns SnapshotFailed if all disks are back on their
// base images, CommitFailed otherwise
func (m *StorageManager) snapshotFailurePhase(vmi *v1.VirtualMachineInstance, dom cli.VirDomain, overlayDir string) api.SnapshotOverlayPhase {
	_, err := expectedOverlayReference(vmi, overlayDir)
	if err == nil {
		err = verifyOverlayDirMounted(overlayDir)
	}
	if err == nil {
		err = verifyAllDisksOnBase(dom, overlayDir)
	}
	if err != nil {
		log.Log.Object(vmi).Reason(err).Warning("Cannot confirm that the disks are back on their base images")
		return api.SnapshotOverlayCommitFailed
	}
	return api.SnapshotOverlaySnapshotFailed
}

func (m *StorageManager) failExternalSnapshot(vmi *v1.VirtualMachineInstance, phase api.SnapshotOverlayPhase, cause error) {
	log.Log.Object(vmi).Reason(cause).Errorf("External snapshot failed, reporting %s", phase)
	m.setSnapshotOverlayPhase(phase, cause.Error())
}

func (m *StorageManager) setSnapshotOverlayPhase(phase api.SnapshotOverlayPhase, message string) {
	m.metadataCache.SnapshotOverlay.WithSafeBlock(func(overlay *api.SnapshotOverlayMetadata, _ bool) {
		overlay.Phase = phase
		overlay.Message = message
	})
}

// buildSnapshotXML builds the domainsnapshot XML. Every disk must be listed,
// libvirt snapshots the ones it was not told about
func buildSnapshotXML(vmi *v1.VirtualMachineInstance, disks, selected []api.Disk, overlayDir string) (string, error) {
	snapshotted := map[string]bool{}
	for _, disk := range selected {
		snapshotted[disk.Target.Device] = true
	}

	domainSnapshot := &api.DomainSnapshot{
		// NO_METADATA, so libvirt keeps no snapshot object to collide with
		Name:          vmi.Name + "-overlay",
		SnapshotDisks: &api.SnapshotDisks{},
	}
	for _, disk := range disks {
		target := disk.Target.Device
		if target == "" {
			continue
		}

		snapshotDisk := api.SnapshotDisk{Name: target, Snapshot: snapshotDiskSkipped}
		if snapshotted[target] {
			snapshotDisk.Snapshot = snapshotDiskExternal
			snapshotDisk.Source = &api.SnapshotDiskSource{File: overlayPath(overlayDir, disk.Alias.GetName())}
		}
		domainSnapshot.SnapshotDisks.Disks = append(domainSnapshot.SnapshotDisks.Disks, snapshotDisk)
	}

	snapshotXML, err := xml.Marshal(domainSnapshot)
	if err != nil {
		return "", fmt.Errorf("failed to marshal the snapshot XML: %w", err)
	}
	return string(snapshotXML), nil
}

// snapshottableDisks returns the disks of the volumes the snapshot captures
func snapshottableDisks(volumes []string, disks []api.Disk) []api.Disk {
	var snapshottableDisks []api.Disk
	for _, disk := range disks {
		if disk.Alias != nil && disk.Target.Device != "" && slices.Contains(volumes, disk.Alias.GetName()) {
			snapshottableDisks = append(snapshottableDisks, disk)
		}
	}
	return snapshottableDisks
}

// overlaidDisks returns the disks that are on an overlay, or back on their base
// image with the overlay still to remove from the scratch volume
func overlaidDisks(dom cli.VirDomain, overlayDir string) ([]api.Disk, error) {
	disks, err := util.GetAllDomainDisks(dom)
	if err != nil {
		return nil, fmt.Errorf("failed to get the disks of the domain: %w", err)
	}
	var overlaid []api.Disk
	for _, disk := range disks {
		if disk.Alias == nil || disk.Target.Device == "" {
			continue
		}
		if !onOverlay(disk, overlayDir) {
			path := overlayPath(overlayDir, disk.Alias.GetName())
			_, err := statOverlayFile(path)
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				return nil, fmt.Errorf("failed to stat the overlay %s: %w", path, err)
			}
		}
		overlaid = append(overlaid, disk)
	}
	return overlaid, nil
}

var statOverlayFile = os.Stat

// verifyAllDisksOnOverlay checks the domain, not the filesystem. libvirt creates
// the overlay files before it switches the domain over
func verifyAllDisksOnOverlay(dom cli.VirDomain, volumes []string, overlayDir string) error {
	disks, err := util.GetAllDomainDisks(dom)
	if err != nil {
		return fmt.Errorf("failed to get the disks of the domain: %w", err)
	}
	for _, disk := range snapshottableDisks(volumes, disks) {
		if expected := overlayPath(overlayDir, disk.Alias.GetName()); disk.Source.File != expected {
			return fmt.Errorf("disk %s is on %q, expected it to be on its overlay %q",
				disk.Target.Device, disk.Source.File, expected)
		}
	}
	return nil
}

// verifyAllDisksOnBase checks that no disk is being written through an overlay
func verifyAllDisksOnBase(dom cli.VirDomain, overlayDir string) error {
	disks, err := util.GetAllDomainDisks(dom)
	if err != nil {
		return fmt.Errorf("failed to get the disks of the domain: %w", err)
	}
	for _, disk := range disks {
		if onOverlay(disk, overlayDir) {
			return fmt.Errorf("disk %s is still on its overlay %q", disk.Target.Device, disk.Source.File)
		}
	}
	return nil
}

// verifyOverlayDirMounted checks that overlayDir is a mount point and not the
// container filesystem
var verifyOverlayDirMounted = func(overlayDir string) error {
	var dirStat, parentStat syscall.Stat_t
	if err := syscall.Stat(overlayDir, &dirStat); err != nil {
		return fmt.Errorf("failed to stat the overlay directory %s: %w", overlayDir, err)
	}
	if err := syscall.Stat(filepath.Dir(overlayDir), &parentStat); err != nil {
		return fmt.Errorf("failed to stat the parent of the overlay directory %s: %w", overlayDir, err)
	}
	if dirStat.Dev == parentStat.Dev {
		return fmt.Errorf("the overlay directory %s is not a mount point, the scratch volume is not attached", overlayDir)
	}
	return nil
}

// onOverlay reports a disk written through its overlay on the scratch volume
func onOverlay(disk api.Disk, overlayDir string) bool {
	return disk.Alias != nil && disk.Source.File == overlayPath(overlayDir, disk.Alias.GetName())
}

func overlayPath(overlayDir, volumeName string) string {
	return filepath.Join(overlayDir, overlayFilePrefix+volumeName+overlayFileSuffix)
}

var overlayVolumeMountDir = hotplugdisk.GetVolumeMountDir

func expectedOverlayReference(vmi *v1.VirtualMachineInstance, overlayDir string) (*storagetypes.SnapshotOverlayReference, error) {
	reference, err := storagetypes.GetOverlaySnapshotReference(vmi)
	if err != nil {
		return nil, err
	}
	if reference == nil {
		return nil, fmt.Errorf("external snapshot transaction reference is missing")
	}
	if overlayDir == "" || overlayScratchDir(vmi) != overlayDir {
		return nil, fmt.Errorf("expected scratch utility volume is not attached")
	}
	return reference, nil
}

func overlayScratchDir(vmi *v1.VirtualMachineInstance) string {
	reference, err := storagetypes.GetOverlaySnapshotReference(vmi)
	if err != nil || reference == nil {
		return ""
	}
	name := storagetypes.ScratchPVCName(reference.ContentUID)
	if pending := vmi.Annotations[storagetypes.PendingOverlayRecoveryAnnotation]; pending != "" && pending != name {
		return ""
	}
	if found, err := utilityvolume.Find(vmi, name, name, v1.SnapshotOverlay); err != nil || !found {
		return ""
	}
	return filepath.Clean(overlayVolumeMountDir(name))
}

func emptyOverlayScratch(overlayDir string) error {
	entries, err := os.ReadDir(overlayDir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.Name() == "lost+found" && entry.IsDir() {
			// Filesystem-owned; the unprivileged launcher cannot read it.
			continue
		}
		return fmt.Errorf("scratch directory is not empty; refusing to overwrite snapshot overlays")
	}
	return nil
}
