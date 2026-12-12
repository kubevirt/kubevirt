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

package virtwrap

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"libvirt.org/go/libvirt"
	"libvirt.org/go/libvirtxml"

	k8sv1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	v1 "kubevirt.io/api/core/v1"
	"kubevirt.io/client-go/log"

	osdisk "kubevirt.io/kubevirt/pkg/os/disk"
	"kubevirt.io/kubevirt/pkg/pointer"
	hotplugdisk "kubevirt.io/kubevirt/pkg/storage/hotplug-disk"
	storagetypes "kubevirt.io/kubevirt/pkg/storage/types"
	"kubevirt.io/kubevirt/pkg/storage/volumepath"
	migrationutils "kubevirt.io/kubevirt/pkg/util/migrations"
	cmdclient "kubevirt.io/kubevirt/pkg/virt-handler/cmd-client"
	migrationproxy "kubevirt.io/kubevirt/pkg/virt-handler/migration-proxy"
	"kubevirt.io/kubevirt/pkg/virt-launcher/metadata"
	"kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap/api"
	"kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap/cli"
	"kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap/converter/vcpu"
	"kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap/device/hostdevice"
	"kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap/device/hostdevice/sriov"
	"kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap/plugins"
	"kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap/stats"
	"kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap/statsconv"
	"kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap/storage"
	"kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap/util"
	"kubevirt.io/kubevirt/pkg/vmitrait"
)

const liveMigrationFailed = "Live migration failed."

const (
	monitorSleepPeriodMS = 400
	monitorLogPeriodMS   = 4000
	monitorLogInterval   = monitorLogPeriodMS / monitorSleepPeriodMS
)

const (
	defaultInitialDowntimeMs   int64 = 150
	defaultDowntimeSteps       int32 = 7
	defaultStartAfterIteration int64 = 3
	defaultCooldownSeconds     int32 = 10
)

type downtimeTuningConfig struct {
	MaxDowntimeMs       uint64
	InitialMs           int64
	Steps               int32
	StartAfterIteration int64
	CooldownSeconds     int32
}

type migrationDisks struct {
	shared         map[string]bool
	generated      map[string]bool
	localToMigrate map[string]bool
}

type migrationMonitor struct {
	l       *LibvirtDomainManager
	vmi     *v1.VirtualMachineInstance
	options *cmdclient.MigrationOptions
	// allowPostCopy follows the migration flags handed to libvirt, which
	// PreMigrationSource hooks may have changed after the options were computed
	allowPostCopy bool

	migrationDone <-chan struct{}
	iterationCh   chan int

	// deadline in seconds for the end-to-end migration to complete
	acceptableCompletionTime int64
	// deadline in seconds for switchover to post-copy or stop-and-copy; initialized as the same value as acceptableCompletionTime
	switchOverDeadline int64
	// timestamp in unix nano migration began
	start int64
	// most recent iteration record (remaining bytes, time elapsed) as reported by QEMU
	iterationRecord iterationRecord
	// whether stall detection is enabled or to use the legacy path
	stallDetectionEnabled bool

	stallDetector *stallDetector
	logger        *log.FilteredLogger

	downtimeTuning    *downtimeTuningConfig
	currentDowntimeMs uint64
	lastTunedAt       time.Time
	nextTuneIteration uint64

	// TODO: fields used by legacy stall detector; to be removed
	lastProgressUpdate int64
	progressWatermark  uint64
	remainingData      uint64
	progressTimeout    int64
}

var libvirtCompressionMethods = map[v1.MigrationCompression]string{
	v1.MigrationCompressionZstd: "zstd",
}

func shouldCompressMigration(options *cmdclient.MigrationOptions) (bool, string) {
	if options.Compression == nil || *options.Compression == "" || *options.Compression == string(v1.MigrationCompressionNone) {
		return false, ""
	}
	method, ok := libvirtCompressionMethods[v1.MigrationCompression(*options.Compression)]
	if !ok {
		log.Log.Warningf("Unsupported migration compression method %q, compression will be disabled", *options.Compression)
		return false, ""
	}
	return true, method
}

func generateMigrationFlags(isBlockMigration, migratePaused bool, options *cmdclient.MigrationOptions) libvirt.DomainMigrateFlags {
	migrateFlags := libvirt.MIGRATE_LIVE | libvirt.MIGRATE_PEER2PEER | libvirt.MIGRATE_PERSIST_DEST

	if isBlockMigration {
		migrateFlags |= libvirt.MIGRATE_NON_SHARED_INC
	}
	if options.UnsafeMigration {
		migrateFlags |= libvirt.MIGRATE_UNSAFE
	}
	if options.AllowAutoConverge {
		migrateFlags |= libvirt.MIGRATE_AUTO_CONVERGE
	}
	if options.AllowPostCopy {
		migrateFlags |= libvirt.MIGRATE_POSTCOPY
	}
	if migratePaused {
		migrateFlags |= libvirt.MIGRATE_PAUSED
	}
	if shouldConfigureParallel, _ := shouldConfigureParallelMigration(options); shouldConfigureParallel {
		migrateFlags |= libvirt.MIGRATE_PARALLEL
	}
	if shouldCompress, _ := shouldCompressMigration(options); shouldCompress {
		migrateFlags |= libvirt.MIGRATE_COMPRESSED
	}

	return migrateFlags

}

func hotUnplugHostDevices(virConn cli.Connection, dom cli.VirDomain) error {
	domainSpec, err := util.GetDomainSpecWithFlags(dom, 0)
	if err != nil {
		return err
	}

	eventChan := make(chan interface{}, hostdevice.MaxConcurrentHotPlugDevicesEvents)
	var callback libvirt.DomainEventDeviceRemovedCallback = func(c *libvirt.Connect, d *libvirt.Domain, event *libvirt.DomainEventDeviceRemoved) {
		eventChan <- event.DevAlias
	}

	if domainEvent := cli.NewDomainEventDeviceRemoved(virConn, dom, callback, eventChan); domainEvent != nil {
		const waitForDetachTimeout = 30 * time.Second
		err := sriov.SafelyDetachHostDevices(domainSpec, domainEvent, dom, waitForDetachTimeout)
		if err != nil {
			return err
		}
	}
	return nil
}

// migratableDomXML returns domain XML for the migration DestXML parameter.
// DOMAIN_XML_MIGRATABLE strips source-only host details; configureLocalDiskToMigrate
// then adjusts local disks and may inject CBT overlay sizes into <metadata>.
func migratableDomXML(dom cli.VirDomain, vmi *v1.VirtualMachineInstance) (string, error) {
	xmlstr, err := dom.GetXMLDesc(libvirt.DOMAIN_XML_MIGRATABLE)
	if err != nil {
		log.Log.Object(vmi).Reason(err).Error("Live migration failed. Failed to get XML.")
		return "", err
	}
	domcfg := &libvirtxml.Domain{}
	if err := domcfg.Unmarshal(xmlstr); err != nil {
		return "", err
	}
	// set slice size for local disks to migrate
	if err := configureLocalDiskToMigrate(domcfg, vmi); err != nil {
		log.Log.Object(vmi).Reason(err).Error("Failed to set size for local disk.")
		return "", err
	}

	return domcfg.Marshal()
}

func (d *migrationDisks) isSharedVolume(name string) bool {
	_, shared := d.shared[name]
	return shared
}

func (d *migrationDisks) isGeneratedVolume(name string) bool {
	_, generated := d.generated[name]
	return generated
}

func (d *migrationDisks) isLocalVolumeToMigrate(name string) bool {
	_, migrate := d.localToMigrate[name]
	return migrate
}

func classifyVolumesForMigration(vmi *v1.VirtualMachineInstance) *migrationDisks {
	// This method collects all VMI volumes that should not be copied during
	// live migration. It also collects all generated disks suck as cloudinit, secrets, ServiceAccount and ConfigMaps
	// to make sure that these are being copied during migration.

	disks := &migrationDisks{
		shared:         make(map[string]bool),
		generated:      make(map[string]bool),
		localToMigrate: make(map[string]bool),
	}
	migrateDisks := make(map[string]bool)
	for _, v := range vmi.Status.MigratedVolumes {
		migrateDisks[v.VolumeName] = true
	}
	for _, volume := range vmi.Spec.Volumes {
		volSrc := volume.VolumeSource
		switch {
		case volSrc.PersistentVolumeClaim != nil || volSrc.DataVolume != nil:
			if _, ok := migrateDisks[volume.Name]; ok {
				disks.localToMigrate[volume.Name] = true
			} else {
				disks.shared[volume.Name] = true
			}
		case volSrc.HostDisk != nil:
			if _, ok := migrateDisks[volume.Name]; ok {
				disks.localToMigrate[volume.Name] = true
			} else if volSrc.HostDisk.Shared != nil && *volSrc.HostDisk.Shared {
				disks.shared[volume.Name] = true
			}
		case volSrc.ConfigMap != nil || volSrc.Secret != nil || volSrc.DownwardAPI != nil ||
			volSrc.ServiceAccount != nil || volSrc.CloudInitNoCloud != nil ||
			volSrc.CloudInitConfigDrive != nil || volSrc.ContainerDisk != nil:
			disks.generated[volume.Name] = true
		}
	}

	return disks
}

func getDiskTargetsForMigration(dom cli.VirDomain, vmi *v1.VirtualMachineInstance) []string {
	// This method collects all VMI disks that needs to be copied during live migration
	// and returns a list of its target device names.
	// Shared volues are being excluded.
	var copyDisks []string
	migrationVols := classifyVolumesForMigration(vmi)
	disks, err := util.GetAllDomainDisks(dom)
	if err != nil {
		log.Log.Object(vmi).Reason(err).Error("failed to parse domain XML to get disks.")
	}
	// the name of the volume should match the alias
	for _, disk := range disks {
		// explicitly skip cd-rom drives
		if disk.Device == "cdrom" {
			continue
		}
		if disk.ReadOnly != nil && !migrationVols.isGeneratedVolume(disk.Alias.GetName()) {
			continue
		}
		if (disk.Type != "file" && disk.Type != "block") || migrationVols.isSharedVolume(disk.Alias.GetName()) {
			continue
		}
		copyDisks = append(copyDisks, disk.Target.Device)
	}
	return copyDisks
}

func (l *LibvirtDomainManager) startMigration(vmi *v1.VirtualMachineInstance, options *cmdclient.MigrationOptions) error {
	if vmi.Status.ChangedBlockTracking != nil && vmi.Status.ChangedBlockTracking.BackupStatus != nil {
		return fmt.Errorf("cannot migrate VMI until backup %s is completed", vmi.Status.ChangedBlockTracking.BackupStatus.BackupName)
	}
	if vmi.Status.MigrationState == nil {
		return fmt.Errorf("cannot migrate VMI until migrationState is ready")
	}

	inProgress, err := l.initializeMigrationMetadata(vmi, v1.MigrationPreCopy)
	if err != nil {
		return err
	}
	if inProgress {
		return nil
	}

	go l.migrate(vmi, options)
	return nil
}

func (l *LibvirtDomainManager) initializeMigrationMetadata(vmi *v1.VirtualMachineInstance, migrationMode v1.MigrationMode) (bool, error) {
	migrationMetadata, exists := l.metadataCache.Migration.Load()
	uid := MigrationUID(vmi)
	if exists && migrationMetadata.UID == uid {
		if migrationMetadata.EndTimestamp == nil {
			// don't stop on currently executing migrations
			return true, nil
		}

		// Don't allow the same migration UID to be executed twice.
		// Migration attempts are like pods. One shot.
		return false, fmt.Errorf("migration job %v already executed, finished at %v, failed: %t, abortStatus: %s",
			migrationMetadata.UID, *migrationMetadata.EndTimestamp, migrationMetadata.Failed, migrationMetadata.AbortStatus)
	}

	now := metav1.Now()
	m := api.MigrationMetadata{
		UID:            uid,
		StartTimestamp: &now,
		Mode:           migrationMode,
	}
	l.metadataCache.CompletedMigration.Set(metadata.CompletedMigrationData{})
	l.metadataCache.Migration.Store(m)
	log.Log.V(4).Infof("initialize migration metadata: %v", m)
	return false, nil
}

// migrationPreparation tracks a migration that has not been handed to libvirt
// yet - from migrate() entry through domain preparation and the PreMigrationSource
// hooks. Until the handoff, cancelMigration can claim the preparation: the hooks'
// context is canceled, and the abort is reported as succeeded only once the
// migration unwinds and fails. After the handoff, an abort is only effective
// once the monitor observes the migration job; until then it fails and is
// retried.
type migrationPreparation struct {
	ctx    context.Context
	cancel context.CancelFunc
	// state moves from preparing to aborted (abort) or handedOff (handoff).
	// aborted is terminal: handoff keeps reporting it, so a later cancelMigration
	// falls through to the active-migration abort path.
	state atomic.Int32
}

const (
	migrationPreparing int32 = iota
	migrationAborted
	migrationHandedOff
)

func newMigrationPreparation() *migrationPreparation {
	ctx, cancel := context.WithCancel(context.Background())
	return &migrationPreparation{ctx: ctx, cancel: cancel}
}

// abort claims the preparation for cancellation. It returns true for exactly
// one caller: the winner cancels the context; the abort is reported as
// succeeded once the migration unwinds and fails.
func (p *migrationPreparation) abort() bool {
	if !p.state.CompareAndSwap(migrationPreparing, migrationAborted) {
		return false
	}
	p.cancel()
	return true
}

// handoff consumes the preparation and reports whether an abort was claimed
// before it. It is idempotent: the preparation can no longer be aborted once
// handed off, and repeated calls keep returning the same answer.
func (p *migrationPreparation) handoff() bool {
	p.state.CompareAndSwap(migrationPreparing, migrationHandedOff)
	return p.state.Load() == migrationAborted
}

func (l *LibvirtDomainManager) cancelMigration(vmi *v1.VirtualMachineInstance) {
	l.metadataCache.Migration.WithSafeBlock(func(migration *api.MigrationMetadata, _ bool) {
		if migration.EndTimestamp != nil || migration.Failed || migration.StartTimestamp == nil {
			log.Log.Object(vmi).Infof("cancel migration ignored: vmi is not migrating")
			return
		}

		switch v1.MigrationAbortStatus(migration.AbortStatus) {
		case v1.MigrationAbortInProgress:
			log.Log.Object(vmi).Infof("cancel migration ignored: abort is already in progress")
			return
		case v1.MigrationAbortSucceeded:
			log.Log.Object(vmi).Infof("cancel migration ignored: abort already succeeded")
			return
		}

		if prep := l.activeMigrationPreparation.Load(); prep != nil && prep.abort() {
			// The claimed abort is reported as succeeded only once the migration
			// unwinds and fails; until then it stays in progress.
			migration.AbortStatus = string(v1.MigrationAbortInProgress)
			log.Log.Object(vmi).Info("Live migration abort claimed during source preparation")
			return
		}

		migration.AbortStatus = string(v1.MigrationAbortInProgress)
		l.asyncMigrationAbort(vmi)
	})
}

func (l *LibvirtDomainManager) setMigrationResult(failed bool, reason string) {
	migrationMetadata, exists := l.metadataCache.Migration.Load()
	if !exists {
		log.Log.Errorf("setMigrationResult called but migration metadata is empty")
		return
	}

	if migrationMetadata.EndTimestamp != nil {
		log.Log.Errorf("setMigrationResult called but migration result has already been reported at %v", migrationMetadata.EndTimestamp)
		return
	}

	if failed {
		switch {
		case v1.MigrationAbortStatus(migrationMetadata.AbortStatus) == v1.MigrationAbortSucceeded:
			reason = "Live migration has been aborted"
		case strings.Contains(standardizeSpaces(reason), "has to be smaller or equal to the actual size of the containing file"):
			reason = fmt.Sprintf("Volume migration cannot be performed because the destination volume is smaller than the source volume: %v", reason)
		}
	}

	l.metadataCache.Migration.WithSafeBlock(func(migrationMetadata *api.MigrationMetadata, _ bool) {
		if failed {
			migrationMetadata.Failed = true
			migrationMetadata.FailureReason = reason
		}

		migrationMetadata.EndTimestamp = pointer.P(metav1.Now())
	})

	logger := log.Log.V(2)
	if !failed {
		logger = logger.V(4)
	}
	logger.Infof("set migration result in metadata: %s", l.metadataCache.Migration.String())
}

func (l *LibvirtDomainManager) setMigrationAbortStatus(abortStatus v1.MigrationAbortStatus) {
	l.metadataCache.Migration.WithSafeBlock(func(migrationMetadata *api.MigrationMetadata, _ bool) {
		migrationMetadata.AbortStatus = string(abortStatus)
	})
	log.Log.V(2).Infof("set migration abort status in metadata: %s", l.metadataCache.Migration.String())
}

func newMigrationMonitor(vmi *v1.VirtualMachineInstance, l *LibvirtDomainManager, options *cmdclient.MigrationOptions, migrationDone <-chan struct{}, allowPostCopy bool) *migrationMonitor {
	stallDetectorEnabled := options.StallDetectorOptions != nil
	monitor := &migrationMonitor{
		l:                        l,
		vmi:                      vmi,
		options:                  options,
		allowPostCopy:            allowPostCopy,
		migrationDone:            migrationDone,
		progressWatermark:        0,
		remainingData:            0,
		progressTimeout:          options.ProgressTimeout,
		acceptableCompletionTime: options.CompletionTimeoutPerGiB * getVMIMigrationDataSize(vmi, l.ephemeralDiskDir),
		stallDetectionEnabled:    stallDetectorEnabled,
		logger:                   log.Log.Object(vmi),
	}

	if stallDetectorEnabled {
		monitor.iterationCh = make(chan int, 16)
		monitor.switchOverDeadline = monitor.acceptableCompletionTime
		monitor.stallDetector = &stallDetector{
			stallDetectorOptions:    *options.StallDetectorOptions,
			maxDowntimeMs:           options.MaxDowntimeMs,
			allowPostCopy:           allowPostCopy,
			allowWorkloadDisruption: options.AllowWorkloadDisruption,
			hasVFIO:                 vmitrait.HasVFIO(vmi),
		}
		monitor.logger.V(3).Infof(
			"initialized migration monitor: stallDetection=%t progressTimeout=%ds completionTimeoutPerGiB=%d maxDowntimeMs=%d allowPostCopy=%t allowWorkloadDisruption=%t "+
				"stallMargin=%d%% stallProgressTimeout=%ds switchoverTimeout=%ds preCopyPossibleFactor=%g patienceWindowDecayFactor=%g bandwidthEWMAAlpha=%g searchLocalMinima=%t completionTimeoutFactor=%g",
			stallDetectorEnabled,
			options.ProgressTimeout,
			options.CompletionTimeoutPerGiB,
			options.MaxDowntimeMs,
			allowPostCopy,
			options.AllowWorkloadDisruption,
			options.StallDetectorOptions.StallMargin,
			options.StallDetectorOptions.StallProgressTimeout,
			options.StallDetectorOptions.SwitchoverTimeout,
			options.StallDetectorOptions.PrecopyPossibleFactor.AsApproximateFloat64(),
			options.StallDetectorOptions.PatienceWindowDecayFactor.AsApproximateFloat64(),
			options.StallDetectorOptions.EwmaAlpha.AsApproximateFloat64(),
			options.StallDetectorOptions.SearchLocalMinima,
			options.StallDetectorOptions.CompletionTimeoutFactor.AsApproximateFloat64(),
		)
		// TODO: this limitation is actively being worked on; remove when resolved. ETA: QEMU 11.1
		if vmitrait.HasVFIO(vmi) {
			monitor.logger.Warning("VFIO VM detected: QEMU remaining-bytes signals may under-report outstanding migration data for VFIO devices. This is a known limitation.")
		}
	}

	monitor.downtimeTuning = newDowntimeTuningConfig(options.MaxDowntimeMs, options.DowntimeTuning)
	if monitor.downtimeTuning != nil {
		monitor.currentDowntimeMs = migrationutils.QEMUDefaultTargetDowntimeMS
		monitor.logger.Infof("downtime tuning enabled: initial=%dms steps=%d startAfterIteration=%d cooldown=%ds ceiling=%dms",
			monitor.downtimeTuning.InitialMs, monitor.downtimeTuning.Steps,
			monitor.downtimeTuning.StartAfterIteration, monitor.downtimeTuning.CooldownSeconds,
			monitor.downtimeTuning.MaxDowntimeMs)
	}

	return monitor
}

func newDowntimeTuningConfig(maxDowntimeMs uint64, dt *v1.DowntimeTuningOptions) *downtimeTuningConfig {
	if dt == nil {
		return nil
	}

	cfg := &downtimeTuningConfig{
		MaxDowntimeMs:       maxDowntimeMs,
		InitialMs:           defaultInitialDowntimeMs,
		Steps:               defaultDowntimeSteps,
		StartAfterIteration: defaultStartAfterIteration,
		CooldownSeconds:     defaultCooldownSeconds,
	}
	if dt.InitialMs != nil && *dt.InitialMs >= 0 {
		cfg.InitialMs = *dt.InitialMs
	}
	if dt.Steps != nil {
		cfg.Steps = max(*dt.Steps, 1)
	}
	if dt.StartAfterIteration != nil && *dt.StartAfterIteration >= 0 {
		cfg.StartAfterIteration = *dt.StartAfterIteration
	}
	if dt.CooldownSeconds != nil {
		cfg.CooldownSeconds = max(*dt.CooldownSeconds, 1)
	}
	if cfg.InitialMs > int64(cfg.MaxDowntimeMs) {
		cfg.InitialMs = int64(cfg.MaxDowntimeMs)
	}
	return cfg
}

func (m *migrationMonitor) tuneDowntime(dom cli.VirDomain, stats *libvirt.DomainJobInfo, logger *log.FilteredLogger) {
	cfg := m.downtimeTuning
	if cfg == nil {
		return
	}

	var newDowntime uint64
	switch {
	case m.lastTunedAt.IsZero():
		newDowntime = uint64(cfg.InitialMs)
	case stats == nil || !stats.MemIterationSet:
		return
	case stats.MemIteration < m.nextTuneIteration:
		return
	case time.Since(m.lastTunedAt) < time.Duration(cfg.CooldownSeconds)*time.Second:
		return
	default:
		step := max((cfg.MaxDowntimeMs-uint64(cfg.InitialMs))/uint64(cfg.Steps), 1)
		newDowntime = min(m.currentDowntimeMs+step, cfg.MaxDowntimeMs)
		if newDowntime <= m.currentDowntimeMs {
			return
		}
	}

	if err := dom.MigrateSetMaxDowntime(newDowntime, 0); err != nil {
		logger.Reason(err).Warningf("downtime tuning: failed to set max_downtime to %dms", newDowntime)
		return
	}
	logger.V(2).Infof("downtime tuning: max_downtime %dms -> %dms (ceiling=%dms)",
		m.currentDowntimeMs, newDowntime, cfg.MaxDowntimeMs)
	m.currentDowntimeMs = newDowntime
	m.lastTunedAt = time.Now()
	m.nextTuneIteration = uint64(cfg.StartAfterIteration)
	if stats != nil {
		m.nextTuneIteration = max(m.nextTuneIteration, stats.MemIteration+1)
	}
}

func (m *migrationMonitor) isMigrationPostCopy() bool {
	migration, _ := m.l.metadataCache.Migration.Load()
	return migration.Mode == v1.MigrationPostCopy
}

func (m *migrationMonitor) isPausedMigration() bool {
	migration, _ := m.l.metadataCache.Migration.Load()
	return migration.Mode == v1.MigrationPaused
}

func (m *migrationMonitor) shouldTriggerTimeout(elapsedNs int64, logger *log.FilteredLogger) bool {
	if m.acceptableCompletionTime == 0 {
		return false
	}

	elapsedSeconds := elapsedNs / int64(time.Second)
	if !m.stallDetectionEnabled {
		return elapsedSeconds > m.acceptableCompletionTime
	}

	if m.isPausedMigration() {
		logger.V(4).Infof("shouldTriggerTimeout: elapsedSeconds=%ds acceptableCompletionTime=%ds paused=true", elapsedSeconds, m.acceptableCompletionTime)
		return elapsedSeconds > m.acceptableCompletionTime
	}

	logger.V(4).Infof("shouldTriggerTimeout: elapsedSeconds=%ds switchOverDeadline=%ds paused=false", elapsedSeconds, m.switchOverDeadline)
	return elapsedSeconds > m.switchOverDeadline
}

func (m *migrationMonitor) shouldAssistMigrationToComplete(elapsedNs int64, logger *log.FilteredLogger) bool {
	return m.options.AllowWorkloadDisruption && m.shouldTriggerTimeout(elapsedNs, logger) && !m.stallDetectionEnabled && m.iterationRecord.iterationNumber > 1
}

func (m *migrationMonitor) scaledCompletionDeadlineSeconds(baseSeconds int64) int64 {
	completionTimeoutFactor := m.options.StallDetectorOptions.CompletionTimeoutFactor.AsApproximateFloat64()
	m.logger.V(4).Infof("scaledCompletionDeadlineSeconds: baseSeconds=%ds, completionTimeoutFactor=%g", baseSeconds, completionTimeoutFactor)
	return int64(float64(baseSeconds) * completionTimeoutFactor)
}

func (m *migrationMonitor) isMigrationProgressing() bool {
	now := time.Now().UTC().UnixNano()

	// check if the migration is progressing
	progressDelay := (now - m.lastProgressUpdate) / int64(time.Second)
	if m.progressTimeout != 0 && progressDelay > m.progressTimeout {
		m.logger.Warningf("live migration stuck for %d seconds", progressDelay)
		return false
	}

	return true
}

func (m *migrationMonitor) isAbortInProgress() bool {
	migration, _ := m.l.metadataCache.Migration.Load()
	return migration.AbortStatus != "" && migration.AbortStatus != string(v1.MigrationAbortFailed)
}

func (m *migrationMonitor) processCompletionTimeouts(dom cli.VirDomain, elapsedNs int64, estimatedDowntimeMs uint32, logger *log.FilteredLogger) {
	sd := m.stallDetector

	if !m.shouldTriggerTimeout(elapsedNs, logger) {
		return
	}

	if m.isMigrationPostCopy() {
		return
	}

	if sd.ewmaBandwidthBps == 0 {
		// In a typical migration, this case should not be possible.
		logger.Error("aborting migration due to illegal state: value of ewmaBandwidthBps not set!")
		m.l.cancelMigration(m.vmi)
		return
	}

	elapsedSeconds := elapsedNs / int64(time.Second)

	if !m.stallDetector.switchoverInitiated && m.iterationRecord.iterationNumber > 1 {

		// safety guard that protects against triggering a switch-over during a network drop
		completable := sd.canFinishByDeadline(elapsedSeconds, m.scaledCompletionDeadlineSeconds(m.acceptableCompletionTime), estimatedDowntimeMs, logger)

		if m.allowPostCopy && !vmitrait.HasVFIO(m.vmi) && completable {
			logger.Info("completion timeout reached: starting post-copy mode to force convergence")
			if err := dom.MigrateStartPostCopy(0); err != nil {
				logger.Reason(err).Error("failed to start post-copy migration")
				return
			}
			m.l.updateVMIMigrationMode(v1.MigrationPostCopy)
			sd.switchoverInitiated = true
			return
		}
		switchoverTimeout := sd.stallDetectorOptions.SwitchoverTimeout
		if m.options.AllowWorkloadDisruption && completable {
			logger.Infof("completion timeout reached: setting max downtime to %dms to force switchover", migrationutils.QEMUMaxMigrationDowntimeMS)
			if err := dom.MigrateSetMaxDowntime(migrationutils.QEMUMaxMigrationDowntimeMS, 0); err != nil {
				logger.Reason(err).Error("setting max downtime failed")
				return
			}
			m.acceptableCompletionTime = m.scaledCompletionDeadlineSeconds(m.acceptableCompletionTime)
			m.switchOverDeadline = elapsedSeconds + switchoverTimeout
			sd.switchoverInitiated = true
			return
		}

	}

	logger.Infof("aborting migration due to completion timeout: elapsedSec=%d acceptableCompletionSec=%d", elapsedSeconds, m.acceptableCompletionTime)
	m.l.cancelMigration(m.vmi)
}

func (m *migrationMonitor) triggerConvergenceAction(dom cli.VirDomain, action convergenceAction, reason string, logger *log.FilteredLogger) {
	sd := m.stallDetector

	sd.switchoverInitiated = true

	switch action {
	case actionNothing:
		sd.switchoverInitiated = false
		logger.V(3).Infof("convergence action is nothing because: %s", reason)
	case actionAbort:
		logger.Warningf("aborting migration: %s", reason)
		m.l.cancelMigration(m.vmi)
	case actionPostCopy:
		logger.Infof("starting post copy mode for migration: %s", reason)
		if err := dom.MigrateStartPostCopy(0); err != nil {
			sd.switchoverInitiated = false
			logger.Reason(err).Error("failed to start post migration")
			return
		}
		m.l.updateVMIMigrationMode(v1.MigrationPostCopy)
	case actionHardStopAndCopy, actionSoftStopAndCopy:
		now := time.Now().UTC().UnixNano()
		elapsedSeconds := (now - m.start) / int64(time.Second)
		switchoverTimeout := sd.stallDetectorOptions.SwitchoverTimeout

		var downtime uint64
		if action == actionHardStopAndCopy {
			downtime = migrationutils.QEMUMaxMigrationDowntimeMS
			logger.Infof("forcing switchover by setting max downtime to %dms: %s", downtime, reason)
		} else {
			downtime = m.options.MaxDowntimeMs
			logger.Infof("max downtime set to %dms: %s", downtime, reason)
		}

		if err := dom.MigrateSetMaxDowntime(downtime, 0); err != nil {
			sd.switchoverInitiated = false
			logger.Reason(err).Error("setting max downtime failed")
			return
		}

		// since stop-and-copy is not guaranteed to start immediately (or ever), a "switch-over" deadline is needed
		m.switchOverDeadline = elapsedSeconds + switchoverTimeout

	default:
		logger.Error("unknown convergence action")
	}
}

// reconcile pause state (i.e. when QEMU triggers its internal switchover, update KubeVirt's state
// to reflect that the VM is now paused)
func (m *migrationMonitor) reconcilePauseState(dom cli.VirDomain, logger *log.FilteredLogger) {
	migrationState, stateReason, err := dom.GetState()
	if err != nil {
		logger.Reason(err).Error("failed to get migration state")
		return
	}
	logger.V(4).Infof("current migration state=%d and stateReason=%d", migrationState, stateReason)
	// The "!m.isMigrationPostCopy()" may seem redundant since in theory a post-copy VM should never report paused
	// reason as DOMAIN_PAUSED_MIGRATION. However, since QEMU itself does NOT make the DOMAIN_PAUSED_MIGRATION v.s.
	// DOMAIN_PAUSED_POSTCOPY distinction, LibVirt relies on internal state to determine which reason to use. This
	// internal state, however, can briefly be stale since LibVirt does not internally update it until QEMU itself
	// reports the VM has entered post-copy.
	if !m.isPausedMigration() && !m.isMigrationPostCopy() &&
		migrationState == libvirt.DOMAIN_PAUSED &&
		stateReason == int(libvirt.DOMAIN_PAUSED_MIGRATION) {
		logger.V(3).Infof("reconciling VM pause state")
		m.l.paused.add(m.vmi.UID)
		m.l.updateVMIMigrationMode(v1.MigrationPaused)
	}
}

func (m *migrationMonitor) handleStallDetection(dom cli.VirDomain, stats *libvirt.DomainJobInfo, elapsedNs int64, isIterationBoundary bool, logger *log.FilteredLogger) {

	// This stall detection mechanism implements VEP 248. In each iteration, pre-copy tries to transfer VM state data (i.e.
	// memory) from source to target. Multiple iterations are required because as the VM transfers data it is
	// actively dirtying new memory. For high-dirty rate VMs with a large writable working set, we would never
	// converge. Stall detection tracks how many bytes are left and if with in a progress timeout window we make
	// little to no progress we are stalled. Then the goal is to manually force trigger switch-over at a local minima
	// of remaining bytes. See VEP for more details.
	sd := m.stallDetector

	if !sd.initialMaxDowntimeSet {
		initialMaxDowntime := m.options.MaxDowntimeMs
		if initialMaxDowntime > migrationutils.QEMUDefaultTargetDowntimeMS {
			initialMaxDowntime = migrationutils.QEMUDefaultTargetDowntimeMS
		}
		if err := dom.MigrateSetMaxDowntime(initialMaxDowntime, 0); err != nil {
			logger.Reason(err).Warning("failed to set initial max downtime")
		} else {
			sd.initialMaxDowntimeSet = true
		}
	}

	m.reconcilePauseState(dom, logger)

	if !m.isAbortInProgress() {
		if stats != nil && stats.Type == libvirt.DOMAIN_JOB_UNBOUNDED &&
			stats.DataRemainingSet && stats.TimeElapsedSet && stats.MemIterationSet {
			// the value in m.iterationRecord is accurate only when (1) we are the start an iteration or (2) if the
			//  VM is paused or (3) if the VM is in post-copy.
			if isIterationBoundary {
				m.iterationRecord.remainingBytes = stats.DataRemaining
				m.iterationRecord.elapsedMs = stats.TimeElapsed
				m.iterationRecord.iterationNumber = stats.MemIteration
				// Iteration 0/1 are setup and first bulk copy. Defer stall actions until dirty-rate data exists.
				if stats.MemIteration > 1 {
					logger.V(4).Info("processing migration iteration boundary for stall detection")
					if stalled := sd.processStallDetectionIteration(m.iterationRecord, logger); stalled {
						estimatedDowntimeMs := sd.estimateDowntimeMs(m.iterationRecord, logger)
						action, reason := sd.decideAction(m.iterationRecord, estimatedDowntimeMs, m.start, m.acceptableCompletionTime, logger)
						m.triggerConvergenceAction(dom, action, reason, logger)
					}
				}
			} else if m.isPausedMigration() || m.isMigrationPostCopy() {
				m.iterationRecord.remainingBytes = stats.DataRemaining
				m.iterationRecord.elapsedMs = stats.TimeElapsed
				m.iterationRecord.iterationNumber = stats.MemIteration
			} else if stats.MemBpsSet {
				sd.updateBandwidthEstimate(stats.MemBps, logger)
			}
		} else if stats == nil {
			logger.V(3).Info("skipping actions for stall detection due to missing job stats")
		} else {
			logger.V(3).Infof("skipping actions for stall detection due to missing stats data: DataRemainingSet=%t, TimeElapsedSet=%t, MemIterationSet=%t, MemBpsSet=%t", stats.DataRemainingSet, stats.TimeElapsedSet, stats.MemIterationSet, stats.MemBpsSet)
		}

		estimatedDowntimeMs := sd.estimateDowntimeMs(m.iterationRecord, logger)
		m.processCompletionTimeouts(dom, elapsedNs, estimatedDowntimeMs, logger)
	}
}

func (m *migrationMonitor) handleLegacyConvergence(dom cli.VirDomain, elapsedNs int64, logger *log.FilteredLogger) {
	now := m.start + elapsedNs

	switch {
	case m.isMigrationPostCopy():
		// Currently, there is nothing for us to track when in Post Copy mode.
		// The reasoning here is that post copy migrations transfer the state
		// directly to the target pod in a way that results in the target pod
		// hosting the active workload while the migration completes.

		// If we were to abort the migration due to a timeout while in post copy,
		// then it would result in that active state being lost.

	case m.shouldAssistMigrationToComplete(elapsedNs, logger) && !m.isPausedMigration():
		if m.allowPostCopy && !vmitrait.HasVFIO(m.vmi) {
			logger.Info("Starting post copy mode for migration")
			// if a migration has stalled too long, post copy will be
			// triggered when allowPostCopy is enabled (post-copy is not supported with VFIO devices)
			err := dom.MigrateStartPostCopy(0)
			if err != nil {
				logger.Reason(err).Error("failed to start post migration")
				return
			}
			m.l.updateVMIMigrationMode(v1.MigrationPostCopy)
		} else if vmitrait.HasVFIO(m.vmi) {
			logger.Info("Setting large max downtime to trigger migration switchover")
			// TODO: once the MDevVGPULiveMigration featuregate graduates
			//  (and even possibly other VFIO live migration featuregates)
			//  we should consider merging this with the "else" case below.
			// Setting a very high max downtime causes QEMU to trigger its
			// internal switchover, which pauses vCPUs and transitions VFIO
			// devices to _STOP_COPY. This is more correct than dom.Suspend()
			// which only pauses vCPUs but leaves VFIO devices in _RUNNING
			// with perpetual dirty page reporting.
			maxDowntimeSec := m.acceptableCompletionTime * 2
			// qemu doesn't allow max downtime larger than 2000s
			err := dom.MigrateSetMaxDowntime(min(uint64(maxDowntimeSec)*1000, uint64(migrationutils.QEMUMaxMigrationDowntimeMS)), 0)
			if err != nil {
				logger.Reason(err).Error("Setting max downtime failed.")
				return
			}
			logger.Infof("Set max downtime to %ds for %s", maxDowntimeSec, m.vmi.GetObjectMeta().GetName())

			m.acceptableCompletionTime = maxDowntimeSec
			m.l.paused.add(m.vmi.UID)
			m.l.updateVMIMigrationMode(v1.MigrationPaused)
		} else {
			logger.Info("Pausing the guest to allow migration to complete")
			// if a migration has stalled too long, the guest will be paused
			// to complete the migration when allowPostCopy is disabled
			err := dom.Suspend()
			if err != nil {
				logger.Reason(err).Error("Signalling suspension failed.")
				return
			}
			logger.Infof("Signaled pause for %s", m.vmi.GetObjectMeta().GetName())

			// update acceptableCompletionTime to prevent premature migration
			// cancellation
			m.acceptableCompletionTime *= 2
			m.l.paused.add(m.vmi.UID)
			m.l.updateVMIMigrationMode(v1.MigrationPaused)
		}

	case !m.isMigrationProgressing():
		// The migration is completely stuck.
		// It usually indicates a problem with the network or qemu's connection handling.
		// In this case, we abort the migration directly without trying to pause/post-copy,
		// since the problem is highly unlikely to be caused by a high dirty rate.
		if !m.isAbortInProgress() {
			progressDelay := now - m.lastProgressUpdate
			logger.Warningf("Aborting migration: stuck for %d seconds", progressDelay/int64(time.Second))
			m.l.cancelMigration(m.vmi)
		}

	case m.shouldTriggerTimeout(elapsedNs, logger):
		// check the overall migration time
		// if the total migration time exceeds an acceptable
		// limit, then the migration will get aborted, but
		// only if post copy migration hasn't been enabled
		if !m.isAbortInProgress() {
			logger.Warningf("Aborting migration: not completed after %d seconds", m.acceptableCompletionTime)
			m.l.cancelMigration(m.vmi)
		}
	}
}

func (m *migrationMonitor) processInflightMigration(dom cli.VirDomain, stats *libvirt.DomainJobInfo, isIterationBoundary bool, logger *log.FilteredLogger) {
	// Migration is running
	now := time.Now().UTC().UnixNano()
	elapsedNs := now - m.start

	if stats != nil && stats.Type == libvirt.DOMAIN_JOB_UNBOUNDED {
		m.l.domainInfoStats = statsconv.Convert_libvirt_DomainJobInfo_To_stats_DomainJobInfo(stats)
		if stats.DataRemainingSet {
			m.remainingData = stats.DataRemaining
		}
		if (m.progressWatermark == 0) || (m.remainingData < m.progressWatermark) {
			m.lastProgressUpdate = now
		}
		m.progressWatermark = m.remainingData
		if stats.MemIterationSet {
			m.iterationRecord.iterationNumber = stats.MemIteration
		}
	}

	if m.stallDetectionEnabled {
		m.handleStallDetection(dom, stats, elapsedNs, isIterationBoundary, logger)
	} else {
		// TODO: to be removed once stall detection graduates
		m.tuneDowntime(dom, stats, logger)
		m.handleLegacyConvergence(dom, elapsedNs, logger)
	}
}

func (m *migrationMonitor) registerIterationCallback(domName string) (int, error) {
	return m.l.virConn.DomainEventMigrationIterationRegister(func(_ *libvirt.Connect, domain *libvirt.Domain, event *libvirt.DomainEventMigrationIteration) {
		name, err := domain.GetName()
		if err != nil || name != domName {
			return
		}

		select {
		case m.iterationCh <- event.Iteration:
			m.logger.V(4).Infof("queued migration iteration event for iteration #%d", event.Iteration)
		default:
			m.logger.V(3).Infof("dropped migration iteration event for iteration #%d: reason=channel-full", event.Iteration)
		}
	})
}

func (m *migrationMonitor) startMonitor(ready chan<- error) {
	vmi := m.vmi

	m.start = time.Now().UTC().UnixNano()
	m.lastProgressUpdate = m.start

	defer func() {
		m.l.domainInfoStats = &stats.DomainJobInfo{}
	}()

	domName := api.VMINamespaceKeyFunc(vmi)
	dom, err := m.l.virConn.LookupDomainByName(domName)

	if err != nil {
		ready <- fmt.Errorf("migration monitor failed to look up domain: %v", err)
		return
	}
	defer dom.Free()
	close(ready) // signal we're ready to monitor migration

	if m.stallDetectionEnabled {
		registrationID, registerErr := m.registerIterationCallback(domName)
		if registerErr != nil {
			m.logger.Reason(registerErr).Error("failed to register migration iteration callback, falling back to legacy stall handling")
			m.stallDetectionEnabled = false
		} else {
			m.logger.V(3).Infof("registered migration iteration callback")
			defer func() {
				if err := m.l.virConn.DomainEventDeregister(registrationID); err != nil {
					m.logger.Reason(err).V(3).Info("failed to deregister migration iteration callback")
				}
			}()
		}
	}

	logInterval := 0
	iterationNumber := 0

	for {
		isIterationBoundary := false
		select {
		case <-m.migrationDone:
			return
		case iterationNumber = <-m.iterationCh:
			isIterationBoundary = true
		case <-time.After(monitorSleepPeriodMS * time.Millisecond):
		}

		var loopLogger *log.FilteredLogger
		if m.stallDetectionEnabled {
			loopSource := "poll"
			if isIterationBoundary {
				loopSource = "event"
			}
			loopLogger = log.Log.Object(vmi).With("source", loopSource).With("iteration", iterationNumber)
		} else {
			loopLogger = log.Log.Object(vmi)
		}

		jobStats, err := dom.GetJobStats(0)
		if err != nil {
			loopLogger.Reason(err).Info("failed to get domain job info")
			jobStats = nil
		}

		m.processInflightMigration(dom, jobStats, isIterationBoundary, loopLogger)

		if jobStats != nil && jobStats.Type == libvirt.DOMAIN_JOB_UNBOUNDED {
			if !isIterationBoundary {
				logInterval++
			}
			if logInterval%monitorLogInterval == 0 || isIterationBoundary {
				LogMigrationInfo(loopLogger, MigrationUID(vmi), jobStats)
			}
		}
	}
}

func MigrationUID(vmi *v1.VirtualMachineInstance) types.UID {
	if s := vmi.Status.MigrationState; s != nil {
		if s.SourceState != nil {
			return s.SourceState.MigrationUID
		}
		return s.MigrationUID
	}
	return ""
}

// LogMigrationInfo logs the same migration info as `virsh -r domjobinfo`
func LogMigrationInfo(logger *log.FilteredLogger, uid types.UID, info *libvirt.DomainJobInfo) {
	bToMiB := func(bytes uint64) uint64 {
		return bytes / 1024 / 1024
	}

	bpsToMbps := func(bytes uint64) uint64 {
		return bytes * 8 / 1000000
	}

	// For completed jobs, Downtime is the final downtime, DowntimeNet contains the actual network overhead during the cutover
	downtimeInfo := fmt.Sprintf("ExpectedDowntime:%dms", info.Downtime)
	if info.DowntimeNetSet && info.DowntimeNet > 0 {
		downtimeInfo = fmt.Sprintf("Downtime:%dms DowntimeNet:%dms", info.Downtime, info.DowntimeNet)
	}

	compressionInfo := ""
	if info.DataProcessed > 0 && info.MemNormalBytes > info.DataProcessed {
		ratio := float64(info.MemNormalBytes) / float64(info.DataProcessed)
		compressionInfo = fmt.Sprintf(" CompressionRatio:%.2fx", ratio)
	}

	autoConvergeInfo := ""
	if info.AutoConvergeThrottleSet {
		autoConvergeInfo = fmt.Sprintf(" AutoConvergeThrottle:%d%%", info.AutoConvergeThrottle)
	}

	logger.V(2).Info(fmt.Sprintf(`Migration info for %s: TimeElapsed:%dms DataProcessed:%dMiB DataRemaining:%dMiB DataTotal:%dMiB `+
		`MemoryProcessed:%dMiB MemoryRemaining:%dMiB MemoryTotal:%dMiB MemoryBandwidth:%dMbps DirtyRate:%dMbps `+
		`Iteration:%d PostcopyRequests:%d ConstantPages:%d NormalPages:%d NormalData:%dMiB %s `+
		`DiskMbps:%d%s%s`,
		uid, info.TimeElapsed, bToMiB(info.DataProcessed), bToMiB(info.DataRemaining), bToMiB(info.DataTotal),
		bToMiB(info.MemProcessed), bToMiB(info.MemRemaining), bToMiB(info.MemTotal), bpsToMbps(info.MemBps), bpsToMbps(info.MemDirtyRate*info.MemPageSize),
		info.MemIteration, info.MemPostcopyReqs, info.MemConstant, info.MemNormal, bToMiB(info.MemNormalBytes), downtimeInfo,
		bpsToMbps(info.DiskBps), compressionInfo, autoConvergeInfo,
	))
}

func (l *LibvirtDomainManager) asyncMigrationAbort(vmi *v1.VirtualMachineInstance) {
	// Libvirt calls (GetJobInfo, AbortJob) can hang indefinitely if the QEMU
	// monitor is unresponsive. Wrap with a timeout.
	l.abortWg.Add(1)
	go func() {
		done := make(chan struct{})
		go func() {
			defer close(done)
			domName := api.VMINamespaceKeyFunc(vmi)
			dom, err := l.virConn.LookupDomainByName(domName)
			if err != nil {
				log.Log.Object(vmi).Reason(err).Warning("failed to cancel migration, domain not found")
				l.setMigrationAbortStatus(v1.MigrationAbortFailed)
				return
			}
			defer dom.Free()
			jobInfo, err := dom.GetJobInfo()
			if err != nil {
				log.Log.Object(vmi).Reason(err).Error("failed to get domain job info")
				l.setMigrationAbortStatus(v1.MigrationAbortFailed)
				return
			}
			if jobInfo.Type == libvirt.DOMAIN_JOB_UNBOUNDED {
				if err := dom.AbortJob(); err != nil {
					log.Log.Object(vmi).Reason(err).Error("failed to cancel migration")
					l.setMigrationAbortStatus(v1.MigrationAbortFailed)
					return
				}
				l.setMigrationAbortStatus(v1.MigrationAbortSucceeded)
				log.Log.Object(vmi).Info("Live migration abort succeeded")
			} else {
				log.Log.Object(vmi).Infof("migration job is not active (type=%d), nothing to abort", jobInfo.Type)
				l.setMigrationAbortStatus(v1.MigrationAbortFailed)
			}
		}()
		select {
		case <-done:
		case <-time.After(30 * time.Second):
			log.Log.Object(vmi).Error("migration abort timed out waiting for libvirt")
			l.setMigrationAbortStatus(v1.MigrationAbortFailed)
		}
		l.abortWg.Done()
	}()
}

func generateDomainName(vmi *v1.VirtualMachineInstance) string {
	namespace := vmi.Namespace
	name := vmi.Name
	if vmi.Status.MigrationState != nil &&
		vmi.Status.MigrationState.TargetState != nil &&
		vmi.Status.MigrationState.TargetState.DomainName != nil &&
		*vmi.Status.MigrationState.TargetState.DomainName != "" &&
		vmi.Status.MigrationState.TargetState.DomainNamespace != nil &&
		*vmi.Status.MigrationState.TargetState.DomainNamespace != "" {
		name = *vmi.Status.MigrationState.TargetState.DomainName
		namespace = *vmi.Status.MigrationState.TargetState.DomainNamespace
	}
	domainName := util.DomainFromNamespaceName(namespace, name)
	log.Log.Object(vmi).Infof("generated target domain name %s", domainName)
	return domainName
}

func generateMigrationParams(dom cli.VirDomain, vmi *v1.VirtualMachineInstance, options *cmdclient.MigrationOptions, virtShareDir string) (*libvirt.DomainMigrateParameters, error) {
	bandwidth, err := vcpu.QuantityToMebiByte(options.Bandwidth)
	if err != nil {
		return nil, err
	}

	xmlstr, err := migratableDomXML(dom, vmi)
	if err != nil {
		return nil, err
	}
	if vmi.Status.MigrationState != nil && vmi.Status.MigrationState.TargetState != nil &&
		vmi.Status.MigrationState.TargetState.VirtualMachineInstanceUID != nil {
		log.Log.Object(vmi).Infof("Replacing VMI UID %s with target VMI UID %s in the XML", vmi.UID, *vmi.Status.MigrationState.TargetState.VirtualMachineInstanceUID)
		// Replace all occurences of the VMI UID in the XML with the target UID.
		xmlstr = strings.ReplaceAll(xmlstr, string(vmi.UID), string(*vmi.Status.MigrationState.TargetState.VirtualMachineInstanceUID))
	}

	parallelMigrationSet, parallelMigrationThreads := shouldConfigureParallelMigration(options)

	key := migrationproxy.ConstructProxyKey(string(vmi.UID), migrationproxy.LibvirtDirectMigrationPort)
	migrURI := fmt.Sprintf("unix://%s", migrationproxy.SourceUnixFile(virtShareDir, key))
	log.Log.Object(vmi).V(5).Infof("migration URI: %s", migrURI)
	params := &libvirt.DomainMigrateParameters{
		URI:                    migrURI,
		URISet:                 true,
		Bandwidth:              bandwidth, // MiB/s
		BandwidthSet:           bandwidth > 0,
		DestXML:                xmlstr,
		DestXMLSet:             true,
		PersistXML:             xmlstr,
		PersistXMLSet:          true,
		ParallelConnectionsSet: parallelMigrationSet,
		ParallelConnections:    parallelMigrationThreads,
		DestName:               generateDomainName(vmi),
		DestNameSet:            true,
	}

	copyDisks := getDiskTargetsForMigration(dom, vmi)
	if len(copyDisks) != 0 {
		params.MigrateDisks = copyDisks
		params.MigrateDisksSet = true
		// add a socket for live block migration
		key := migrationproxy.ConstructProxyKey(string(vmi.UID), migrationproxy.LibvirtBlockMigrationPort)
		disksURI := fmt.Sprintf("unix://%s", migrationproxy.SourceUnixFile(virtShareDir, key))
		params.DisksURI = disksURI
		params.DisksURISet = true
		params.MigrateDisksDetectZeroesList = copyDisks
		params.MigrateDisksDetectZeroesSet = true
	}

	if shouldCompress, method := shouldCompressMigration(options); shouldCompress {
		params.CompressionSet = true
		params.Compression = method
		log.Log.Object(vmi).Infof("Migration compression enabled: method=%s", method)
	}
	if options.AllowAutoConverge {
		log.Log.Object(vmi).Info("Migration autoconverge enabled")
	}

	log.Log.Object(vmi).Infof("generated migration parameters: %+v", params)
	return params, nil
}

type getDiskVirtualSizeFuncType func(disk *libvirtxml.DomainDisk) (int64, error)

var getDiskVirtualSizeFunc getDiskVirtualSizeFuncType

func init() {
	getDiskVirtualSizeFunc = getDiskVirtualSize
}

// getDiskVirtualSize return the size of a local volume to migrate.
// See suggestion in: https://issues.redhat.com/browse/RHEL-4607
// For CBT disks (qcow2 overlay + dataStore), measure the overlay itself; the
// dataStore path is the backend and can disagree with the overlay virtual size.
// The overlay is open by source QEMU, so qemu-img needs --force-share (-U).
func getDiskVirtualSize(disk *libvirtxml.DomainDisk) (int64, error) {
	path, forceShare, err := diskPathForVirtualSize(disk)
	if err != nil {
		return -1, err
	}
	var info *osdisk.DiskInfo
	if forceShare {
		info, err = osdisk.GetDiskInfoForceShare(path)
	} else {
		info, err = osdisk.GetDiskInfo(path)
	}
	if err != nil {
		return -1, err
	}
	return info.VirtualSize, nil
}

// diskPathForVirtualSize returns the path qemu-img should inspect for virtual
// size. CBT disks use the overlay file (still open by QEMU; forceShare).
func diskPathForVirtualSize(disk *libvirtxml.DomainDisk) (path string, forceShare bool, err error) {
	if disk != nil && disk.Source != nil && disk.Source.DataStore != nil {
		if disk.Source.File == nil || disk.Source.File.File == "" {
			return "", false, fmt.Errorf("CBT disk missing overlay file path")
		}
		return disk.Source.File.File, true, nil
	}
	path, err = getDiskPathFromSource(disk.Source)
	return path, false, err
}

func getDiskPathFromSource(source *libvirtxml.DomainDiskSource) (string, error) {
	var path string
	if source == nil {
		return "", fmt.Errorf("empty source for the disk")
	}

	if source.DataStore != nil {
		if source.DataStore.Source == nil {
			return "", fmt.Errorf("disk has initialized datastore with no source")
		}
		source = source.DataStore.Source
	}

	switch {
	case source.File != nil:
		path = source.File.File
	case source.Block != nil:
		path = source.Block.Dev
	default:
		return "", fmt.Errorf("no path set")
	}

	return path, nil
}

func getDiskName(disk *libvirtxml.DomainDisk) string {
	if disk == nil || disk.Alias == nil {
		return ""
	}
	return api.UserAliasToName(disk.Alias.Name)
}

func getMigrateVolumeForCondition(vmi *v1.VirtualMachineInstance, condition func(info *v1.StorageMigratedVolumeInfo) bool) map[string]bool {
	res := make(map[string]bool)

	for _, v := range vmi.Status.MigratedVolumes {
		if v.SourcePVCInfo == nil || v.DestinationPVCInfo == nil {
			continue
		}
		if v.SourcePVCInfo.VolumeMode == nil || v.DestinationPVCInfo.VolumeMode == nil {
			continue
		}
		if condition(&v) {
			res[v.VolumeName] = true
		}
	}
	return res
}

func getFsSrcBlockDstVols(vmi *v1.VirtualMachineInstance) map[string]bool {
	return getMigrateVolumeForCondition(vmi, func(v *v1.StorageMigratedVolumeInfo) bool {
		if v == nil {
			return false
		}
		if *v.SourcePVCInfo.VolumeMode == k8sv1.PersistentVolumeFilesystem &&
			*v.DestinationPVCInfo.VolumeMode == k8sv1.PersistentVolumeBlock {
			return true
		}
		return false
	})
}

func getBlockSrcFsDstVols(vmi *v1.VirtualMachineInstance) map[string]bool {
	return getMigrateVolumeForCondition(vmi, func(v *v1.StorageMigratedVolumeInfo) bool {
		if v == nil {
			return false
		}
		if *v.SourcePVCInfo.VolumeMode == k8sv1.PersistentVolumeBlock &&
			*v.DestinationPVCInfo.VolumeMode == k8sv1.PersistentVolumeFilesystem {
			return true
		}
		return false
	})
}

// configureLocalDiskToMigrate modifies the domain XML for the volume migration. For example, it sets the slice to allow the migration to a destination
// volume with different size then the source, or it adjust the XML configuration when it migrates from a filesystem source to a block destination or
// vice versa.
func configureLocalDiskToMigrate(dom *libvirtxml.Domain, vmi *v1.VirtualMachineInstance) error {
	if dom.Devices == nil {
		return nil
	}

	migDisks := classifyVolumesForMigration(vmi)
	fsSrcBlockDstVols := getFsSrcBlockDstVols(vmi)
	blockSrcFsDstVols := getBlockSrcFsDstVols(vmi)
	hotplugVols := make(map[string]bool)

	for _, v := range vmi.Spec.Volumes {
		if storagetypes.IsHotplugVolume(&v) {
			hotplugVols[v.Name] = true
		}
	}

	cbtOverlaySizes := make(map[string]int64)
	for i, d := range dom.Devices.Disks {
		if d.Alias == nil {
			return fmt.Errorf("empty alias")
		}
		name := getDiskName(&d)
		hasDataStore := d.Source != nil &&
			d.Source.DataStore != nil &&
			d.Source.DataStore.Source != nil
		migrating := migDisks.isLocalVolumeToMigrate(name)

		// CBT qcow2+dataStore disks need the source virtual size on every live
		// migration (including shared RWX volumes that are not volume-migrated).
		// The target premigration hook sizes the overlay from DestXML metadata.
		var size int64
		if hasDataStore || migrating {
			var err error
			size, err = getDiskVirtualSizeFunc(&d)
			if err != nil {
				return err
			}
		}
		if hasDataStore {
			cbtOverlaySizes[name] = size
		}

		if !migrating {
			continue
		}
		// Configure the slice to enable to migrate the volume to a destination with different size
		// See suggestion in: https://issues.redhat.com/browse/RHEL-4607
		var source *libvirtxml.DomainDiskSource
		if hasDataStore {
			source = dom.Devices.Disks[i].Source.DataStore.Source
		} else {
			source = dom.Devices.Disks[i].Source
		}

		// CBT disks cannot use slices (rejected on dataStore; invalid on overlay).
		// Non-CBT disks keep RHEL-4607 slices. CBT sizes were already recorded above.
		if !hasDataStore && source.Slices == nil {
			source.Slices = &libvirtxml.DomainDiskSlices{
				Slices: []libvirtxml.DomainDiskSlice{
					{
						Type:   "storage",
						Offset: 0,
						Size:   uint(size),
					},
				}}
		}
		var path string
		_, hotplugVol := hotplugVols[name]
		// Adjust the XML configuration when it migrates from a filesystem source to a block destination or vice versa
		if _, ok := fsSrcBlockDstVols[name]; ok {
			log.Log.V(2).Infof("Replace filesystem source with block destination for volume %s", name)
			if hotplugVol {
				path = hotplugdisk.GetVolumeMountDir(name)
			} else {
				path = filepath.Join(string(filepath.Separator), "dev", name)
			}
			source.Block = &libvirtxml.DomainDiskSourceBlock{Dev: path}
			source.File = nil
		}
		if _, ok := blockSrcFsDstVols[name]; ok {
			log.Log.V(2).Infof("Replace block source with destination for volume %s", name)
			if hotplugVol {
				path = hotplugdisk.GetVolumeMountDir(name) + ".img"
			} else {
				path = volumepath.Filesystem(name)
			}
			source.File = &libvirtxml.DomainDiskSourceFile{File: path}
			source.Block = nil
		}
	}
	if err := storage.SetMigrationDiskSizes(dom, cbtOverlaySizes); err != nil {
		return fmt.Errorf("failed to set CBT migration disk sizes in DestXML metadata: %w", err)
	}

	return nil
}

func (l *LibvirtDomainManager) migrateHelper(prep *migrationPreparation, vmi *v1.VirtualMachineInstance, options *cmdclient.MigrationOptions, migrationDone <-chan struct{}) error {

	var err error
	var params *libvirt.DomainMigrateParameters

	domName := api.VMINamespaceKeyFunc(vmi)
	dom, err := l.virConn.LookupDomainByName(domName)
	if err != nil {
		return err
	}
	defer dom.Free()

	migratePaused, err := isDomainPaused(dom)
	if err != nil {
		return fmt.Errorf("failed to retrive domain state")
	}
	migrateFlags := generateMigrationFlags(vmi.IsBlockMigration(), migratePaused, options)

	// anything that modifies the domain needs to be performed with the domainModifyLock held
	// The domain params and unHotplug need to be performed in a critical section together.
	critSection := func() error {
		l.domainModifyLock.Lock()
		defer l.domainModifyLock.Unlock()

		if err := prepareDomainForMigration(l.virConn, dom); err != nil {
			return fmt.Errorf("error encountered during preparing domain for migration: %v", err)
		}
		params, err = generateMigrationParams(dom, vmi, options, l.virtShareDir)
		if err != nil {
			return fmt.Errorf("error encountered while generating migration parameters: %v", err)
		}

		return nil
	}
	err = critSection()
	if err != nil {
		return err
	}

	// PreMigrationSource hooks run outside domainModifyLock because a blocked sidecar must not
	// stall other domain operations gated by that lock. The plugin snapshot comes from the
	// preceding SyncVirtualMachine command.
	migrateFlags, params, err = plugins.ApplyPreMigrationSourceHooks(prep.ctx, plugins.GetPlugins(), vmi, migrateFlags, params)

	// The monitor starts only after the hooks returned, so it always sees the flags libvirt
	// gets and hook time does not count towards the migration timeouts.
	if err == nil {
		allowPostCopy := migrateFlags&libvirt.MIGRATE_POSTCOPY != 0
		monitor := newMigrationMonitor(vmi, l, options, migrationDone, allowPostCopy)
		monitorReady := make(chan error, 1)
		go monitor.startMonitor(monitorReady)
		if readyErr := <-monitorReady; readyErr != nil {
			log.Log.Object(vmi).Reason(readyErr).Error("migration monitor failed to start")
			err = readyErr
		}
	}

	// Always hand off the preparation once the hooks return, even on failure, so an abort
	// request can't land after this point and later report success on a migration that
	// already failed.
	aborted := prep.handoff()
	if err == nil && aborted {
		err = fmt.Errorf("live migration was aborted before it was handed off to libvirt")
	}
	if err != nil {
		return err
	}

	// initiate the live migration
	var dstURI string
	if vmitrait.IsNonRoot(vmi) {
		dstURI = fmt.Sprintf("qemu+unix:///session?socket=%s", migrationproxy.SourceUnixFile(l.virtShareDir, string(vmi.UID)))
	} else {
		dstURI = fmt.Sprintf("qemu+unix:///system?socket=%s", migrationproxy.SourceUnixFile(l.virtShareDir, string(vmi.UID)))
	}

	err = dom.MigrateToURI3(dstURI, params, migrateFlags)
	l.abortWg.Wait() // wait for in-flight cancellation
	if err != nil {
		log.Log.Object(vmi).Errorf("error encountered during MigrateToURI3 libvirt api call: %v", err)
		return err
	}

	return nil
}

// prepareDomainForMigration perform necessary operation
// on the source domain just before migration
func prepareDomainForMigration(virtConn cli.Connection, domain cli.VirDomain) error {
	return hotUnplugHostDevices(virtConn, domain)
}

func shouldImmediatelyFailMigration(vmi *v1.VirtualMachineInstance) bool {
	if vmi.Annotations == nil {
		return false
	}

	_, shouldFail := vmi.Annotations[v1.FuncTestForceLauncherMigrationFailureAnnotation]
	return shouldFail
}

func (l *LibvirtDomainManager) migrate(vmi *v1.VirtualMachineInstance, options *cmdclient.MigrationOptions) {
	if shouldImmediatelyFailMigration(vmi) {
		log.Log.Object(vmi).Error("Live migration failed. Failure is forced by functional tests suite.")
		l.setMigrationResult(true, "Failed migration to satisfy functional test condition")
		return
	}

	prep := newMigrationPreparation()
	// The fast abort path is armed only when PreMigrationSource hooks will run; without
	// them, migrateHelper reaches libvirt without waiting on a sidecar and cancels keep
	// taking the upstream asyncMigrationAbort path. The selection re-runs when the hooks
	// execute - the snapshot only changes on the next SyncVirtualMachine - so a
	// disagreement only shifts which abort path is taken.
	if plugins.PreMigrationSourceHooksSelected(vmi) {
		l.activeMigrationPreparation.Store(prep)
	}
	// LIFO: unregister before cancel, so a concurrent cancelMigration cannot claim an
	// abort on a finished migration; CompareAndSwap, not Store, so a newer migration's
	// registration survives.
	defer prep.cancel()
	defer l.activeMigrationPreparation.CompareAndSwap(prep, nil)

	migrationDone := make(chan struct{})
	defer close(migrationDone)

	log.Log.Object(vmi).Infof("Initiating live migration.")
	if options.UnsafeMigration {
		log.Log.Object(vmi).Info("UNSAFE_MIGRATION flag is set, libvirt's migration checks will be disabled!")
	}

	err := l.migrateHelper(prep, vmi, options, migrationDone)
	if err != nil {
		log.Log.Object(vmi).Reason(err).Error(liveMigrationFailed)
		if prep.handoff() {
			l.setMigrationAbortStatus(v1.MigrationAbortSucceeded)
		}
		l.setMigrationResult(true, err.Error())
		return
	}

	log.Log.Object(vmi).Infof("Live migration succeeded.")
	l.setMigrationResult(false, "")
}

func (l *LibvirtDomainManager) updateVMIMigrationMode(mode v1.MigrationMode) {
	l.metadataCache.Migration.WithSafeBlock(func(migrationMetadata *api.MigrationMetadata, _ bool) {
		migrationMetadata.Mode = mode
	})
	log.Log.V(4).Infof("Migration mode set in metadata: %s", l.metadataCache.Migration.String())
}

func shouldConfigureParallelMigration(options *cmdclient.MigrationOptions) (shouldConfigure bool, threadsCount int) {
	if options == nil {
		return
	}
	if options.ParallelMigrationThreads == nil {
		return
	}

	shouldConfigure = true
	threadsCount = int(*options.ParallelMigrationThreads)
	return
}

func standardizeSpaces(s string) string {
	return strings.Join(strings.Fields(s), " ")
}
