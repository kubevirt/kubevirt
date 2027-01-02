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
	"fmt"
	"time"

	"kubevirt.io/client-go/log"

	cmdclient "kubevirt.io/kubevirt/pkg/virt-handler/cmd-client"
	"kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap/cli"
)

type convergenceAction int

const (
	actionNothing convergenceAction = iota
	actionAbort
	actionPostCopy
	actionStopAndCopy
	actionUpdateSetMaxDowntime
	actionUpdateSetLocalMinTargetDowntime
)

type iterationRecord struct {
	elapsedMs           uint64
	remainingBytes      uint64
	estimatedDowntimeMs uint64
	iterationNumber     uint64
}

type stallDetector struct {
	stallDetectorOptions cmdclient.StallDetectorOptions
	maxDowntimeMs        uint64

	// a bool indicating whether initial max downtime has been set (only set when maxDowntimeMs < 300, the default QEMU target downtime)
	initialMaxDowntimeSet bool
	// iteration records with the potential to end up in minRecordOutsideWindow
	minCandidates []iterationRecord
	// smallest iteration record outside the progressTimeout window
	minRecordOutsideWindow iterationRecord
	lastIterationElapsedMs uint64
	localMinimumWindow     slidingWindowMinimum
	// whether migration is currently stalled
	stallDetected bool
	// migration policy flags (set once at init, immutable during migration)
	allowPostCopy           bool
	allowWorkloadDisruption bool
	hasVFIO                 bool
}

func newStallDetector(options *cmdclient.MigrationOptions, allowPostCopy, hasVFIO bool) *stallDetector {
	detectorOptions := *options.StallDetectorOptions
	return &stallDetector{
		stallDetectorOptions:    detectorOptions,
		maxDowntimeMs:           options.MaxDowntimeMs,
		localMinimumWindow:      slidingWindowMinimum{durationSeconds: uint64(detectorOptions.StallProgressTimeout)},
		allowPostCopy:           allowPostCopy,
		allowWorkloadDisruption: options.AllowWorkloadDisruption,
		hasVFIO:                 hasVFIO,
	}
}

func bytesToMiB(bytes uint64) float32 {
	return float32(bytes) / float32(1024) / float32(1024)
}

func (sd *stallDetector) updateMinRecordOutsideWindowCandidates(record iterationRecord, logger *log.FilteredLogger) {
	progressTimeoutMs := uint64(sd.stallDetectorOptions.StallProgressTimeout) * 1000
	agedOut := 0
	for len(sd.minCandidates) > 0 {
		oldestCandidate := sd.minCandidates[0]
		// record.elapsedMs > oldestCandidate.elapsedMs because record.elapsedMs is monotonically increasing
		ageMs := record.elapsedMs - oldestCandidate.elapsedMs
		if ageMs < progressTimeoutMs {
			break
		}

		sd.minCandidates = sd.minCandidates[1:]
		if sd.minRecordOutsideWindow == (iterationRecord{}) || oldestCandidate.remainingBytes < sd.minRecordOutsideWindow.remainingBytes {
			sd.minRecordOutsideWindow = oldestCandidate
		}
		agedOut++
	}
	if agedOut > 0 {
		outsideWindowMin := uint64(0)
		if sd.minRecordOutsideWindow != (iterationRecord{}) {
			outsideWindowMin = sd.minRecordOutsideWindow.remainingBytes
		}
		logger.V(4).Infof("aged out candidates: count=%d iterElapsedMs=%dms outsideWindowMinRemainingBytes=%.2fMib remainingCandidates=%d", agedOut, record.elapsedMs, bytesToMiB(outsideWindowMin), len(sd.minCandidates))
	}

	// optimization: candidates larger than the current out-of-window min can never become relevant.
	if sd.minRecordOutsideWindow != (iterationRecord{}) && record.remainingBytes > sd.minRecordOutsideWindow.remainingBytes {
		logger.V(4).Infof("skipping candidate above outside-window min: remainingBytes=%.2fMib outsideWindowMin=%.2fMib ", bytesToMiB(record.remainingBytes), bytesToMiB(sd.minRecordOutsideWindow.remainingBytes))
		return
	}

	// optimization: candidates preceded by a smaller value.
	if len(sd.minCandidates) > 0 && record.remainingBytes >= sd.minCandidates[len(sd.minCandidates)-1].remainingBytes {
		logger.V(4).Infof("skipping candidate that is not a new minimum: remainingBytes=%.2fMib lastCandidateRemainingBytes=%.2fMib", bytesToMiB(record.remainingBytes), bytesToMiB(sd.minCandidates[len(sd.minCandidates)-1].remainingBytes))
		return
	}

	sd.minCandidates = append(sd.minCandidates, record)
	logger.V(4).Infof("added candidate minimum: iterElapsedMs=%dms remainingBytes=%.2fMib candidates=%d", record.elapsedMs, bytesToMiB(record.remainingBytes), len(sd.minCandidates))
}

func (sd *stallDetector) checkStallCondition(remainingBytes uint64, logger *log.FilteredLogger) bool {
	if sd.minRecordOutsideWindow == (iterationRecord{}) {
		logger.V(4).Infof("stall check skipped: no outside-window minimum yet, remainingBytes=%.2fMib", bytesToMiB(remainingBytes))
		return false
	}

	stallMargin := float64(sd.stallDetectorOptions.StallMargin) / 100
	stallThreshold := uint64(float64(sd.minRecordOutsideWindow.remainingBytes) * (1 - stallMargin))
	stalled := remainingBytes >= stallThreshold
	logger.V(4).Infof("stall check result: remainingBytes=%.2fMiB outsideWindowMinRemainingBytes=%.2fMiB threshold=%.2fMiB stalled=%t", bytesToMiB(remainingBytes), bytesToMiB(sd.minRecordOutsideWindow.remainingBytes), bytesToMiB(stallThreshold), stalled)
	return stalled
}

func (sd *stallDetector) canFinishByDeadline(elapsedSeconds int64, deadlineSeconds int64, estimatedDowntimeMs uint64, logger *log.FilteredLogger) bool {
	if estimatedDowntimeMs == 0 {
		logger.V(3).Info("downtime estimate data unavailable, cannot estimate migration completion")
		return false
	}
	remainingBudgetMs := (deadlineSeconds - elapsedSeconds) * 1000
	logger.V(4).Infof("canFinishByDeadline: elapsedSeconds=%ds deadlineSeconds=%ds estimatedDowntimeMs=%dms remainingBudgetMs=%dms", elapsedSeconds, deadlineSeconds, estimatedDowntimeMs, remainingBudgetMs)
	return int64(estimatedDowntimeMs) <= remainingBudgetMs
}

func (sd *stallDetector) targetDowntime(windowMin uint64) uint64 {
	threshold := float64(windowMin) * float64(100+sd.stallDetectorOptions.StallMargin) / 100
	return uint64(threshold)
}

func (sd *stallDetector) isNearLocalMinimum(record iterationRecord, logger *log.FilteredLogger) bool {
	minimum, exists := sd.localMinimumWindow.minimum()
	if !exists {
		logger.Errorf("migration stall detector is in an illegal state")
		return false
	}
	downtimeWindowMin := minimum.value
	targetDowntimeThreshold := sd.targetDowntime(downtimeWindowMin)
	nearMinimum := record.estimatedDowntimeMs <= targetDowntimeThreshold
	logger.V(4).Infof("switchover margin check: remainingBytes=%.2fMiB downtimeWindowMin=%dms targetDowntimeThreshold=%dms nearMinimum=%t", bytesToMiB(record.remainingBytes), downtimeWindowMin, targetDowntimeThreshold, nearMinimum)
	return nearMinimum
}

func (sd *stallDetector) processStallDetectionIteration(record iterationRecord, logger *log.FilteredLogger) bool {
	if record.estimatedDowntimeMs == 0 {
		logger.V(4).Info("skipping stall-detection iteration because estimated downtime data is unavailable")
		return false
	}

	// Libvirt job elapsed time can regress if the host wall clock moves backward.
	if record.elapsedMs < sd.lastIterationElapsedMs {
		logger.V(3).Infof("ignoring regressed job elapsed time for stall detection: previousElapsedMs=%d elapsedMs=%d", sd.lastIterationElapsedMs, record.elapsedMs)
		return false
	}

	logger.V(4).Infof("processing stall-detection iteration: iterElapsedMs=%dms remainingBytes=%.2fMib estimatedDowntimeMs=%d", record.elapsedMs, bytesToMiB(record.remainingBytes), record.estimatedDowntimeMs)
	sd.updateMinRecordOutsideWindowCandidates(record, logger)
	if sd.stallDetectorOptions.SearchLocalMinima {
		sd.localMinimumWindow.add(record.elapsedMs, record.estimatedDowntimeMs)
	}
	sd.lastIterationElapsedMs = record.elapsedMs

	if !sd.stallDetected && sd.checkStallCondition(record.remainingBytes, logger) {
		sd.stallDetected = true
		logger.V(3).Infof("stall detected: remainingBytes=%.2fMiB outsideWindowMin=%.2fMiB", bytesToMiB(record.remainingBytes), bytesToMiB(sd.minRecordOutsideWindow.remainingBytes))
	}
	return sd.stallDetected
}

func (sd *stallDetector) updateTargetDowntime(dom cli.VirDomain, logger *log.FilteredLogger) {
	localMinimum, exists := sd.localMinimumWindow.minimum()
	if exists {
		targetDowntime := sd.targetDowntime(localMinimum.value)
		var err error
		if targetDowntime <= sd.maxDowntimeMs {
			err = dom.MigrateSetMaxDowntime(targetDowntime, 0)
		} else {
			err = dom.MigrateSetMaxDowntime(sd.maxDowntimeMs, 0)
		}
		if err != nil {
			logger.Reason(err).Error("setting target downtime failed")
		}
	}
}

func (sd *stallDetector) decideAction(record iterationRecord, startTimeNs int64, acceptableCompletionTime int64, logger *log.FilteredLogger) (convergenceAction, string) {

	searchLocalMinima := sd.stallDetectorOptions.SearchLocalMinima
	if searchLocalMinima && !sd.isNearLocalMinimum(record, logger) {
		return actionNothing, "not at a local minima yet"
	}

	var localMinLogMessage string
	localMinimumDowntime, localMinExists := sd.localMinimumWindow.minimum()
	if !localMinExists || !searchLocalMinima {
		localMinLogMessage = "local minima search skipped: "
	} else {
		localMinLogMessage = fmt.Sprintf("arrived at a local minima: localMinimumDowntime=%dms ", localMinimumDowntime.value)
	}

	estimatedDowntimeMs := record.estimatedDowntimeMs
	logger.V(4).Infof(localMinLogMessage+"remainingBytes=%.2fMib iterElapsedMs=%dms estimatedDowntimeMs=%dms maxDowntimeMs=%dms allowPostCopy=%t allowWorkloadDisruption=%t",
		bytesToMiB(record.remainingBytes),
		record.elapsedMs,
		estimatedDowntimeMs,
		sd.maxDowntimeMs,
		sd.allowPostCopy,
		sd.allowWorkloadDisruption,
	)

	now := time.Now().UTC().UnixNano()
	elapsedSeconds := (now - startTimeNs) / int64(time.Second)

	// usually this case can only be triggered by a sudden network drop unless acceptableCompletionTime is very small
	completionTimeoutFactor := sd.stallDetectorOptions.CompletionTimeoutFactor.AsApproximateFloat64()
	deadlineSeconds := int64(float64(acceptableCompletionTime) * completionTimeoutFactor)
	if !sd.canFinishByDeadline(elapsedSeconds, deadlineSeconds, estimatedDowntimeMs, logger) {
		remainingBudgetMs := (deadlineSeconds - elapsedSeconds) * 1000
		return actionNothing, fmt.Sprintf("estimated transfer time (%dms) exceeds remaining budget (%dms) before completion deadline (%ds)", estimatedDowntimeMs, remainingBudgetMs, deadlineSeconds)
	}

	if sd.allowWorkloadDisruption && sd.allowPostCopy && !sd.hasVFIO {
		return actionPostCopy, fmt.Sprintf("estimated transfer time %dms is a local minima", estimatedDowntimeMs)
	}

	if !localMinExists || !searchLocalMinima {
		return actionStopAndCopy, fmt.Sprint("local minimum search skipped: estimatedDowntimeMs=%d", estimatedDowntimeMs)
	}

	updateReason := fmt.Sprintf("waiting for hypervisor to trigger switchover: estimatedDowntimeMs=%d, localMinimum=%d", estimatedDowntimeMs, localMinimumDowntime)

	targetDowntime := sd.targetDowntime(localMinimumDowntime.value)
	if !sd.allowWorkloadDisruption && targetDowntime > sd.maxDowntimeMs {
		return actionUpdateSetMaxDowntime, updateReason
	}

	return actionUpdateSetLocalMinTargetDowntime, updateReason

}
