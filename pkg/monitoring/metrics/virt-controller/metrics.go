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

package virtcontroller

import (
	"fmt"
	"time"

	"github.com/rhobs/operator-observability-toolkit/pkg/operatormetrics"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/cache"

	"kubevirt.io/client-go/kubecli"

	"kubevirt.io/kubevirt/pkg/monitoring/metrics/common/client"
	"kubevirt.io/kubevirt/pkg/monitoring/metrics/common/vmisync"
	"kubevirt.io/kubevirt/pkg/monitoring/metrics/common/workqueue"
	virtconfig "kubevirt.io/kubevirt/pkg/virt-config"
)

const (
	logVerbosityDebug = 4
)

// Cluster-state series (VM, VMI, and migration phase) are exported by the
// observability controller. virt-controller keeps the signals that are
// produced as the controllers run: component health, leadership, phase
// transition histograms, and the snapshot success timestamp.
var metrics = [][]operatormetrics.Metric{
	componentMetrics,
	migrationMetrics,
	perfscaleMetrics,
	vmSnapshotMetrics,
}

// Indexers and Stores keep the SetupMetrics signature virt-controller already
// calls. The cluster-state collectors that read them are not registered.
type Indexers struct {
	VMIMigration cache.Indexer
	KVPod        cache.Indexer
}

type Stores struct {
	VM                    cache.Store
	VMI                   cache.Store
	PersistentVolumeClaim cache.Store
	Instancetype          cache.Store
	ClusterInstancetype   cache.Store
	Preference            cache.Store
	ClusterPreference     cache.Store
	ControllerRevision    cache.Store
}

func SetupMetrics(
	_ *Indexers,
	_ *Stores,
	_ *virtconfig.ClusterConfig,
	_ kubecli.KubevirtClient,
) error {
	if err := client.SetupMetrics(); err != nil {
		return err
	}

	if err := workqueue.SetupMetrics(); err != nil {
		return err
	}

	if err := vmisync.SetupMetrics(); err != nil {
		return err
	}

	return operatormetrics.RegisterMetrics(metrics...)
}

func RegisterLeaderMetrics() error {
	if err := operatormetrics.RegisterMetrics(leaderMetrics); err != nil {
		return err
	}

	return nil
}

// UpdateVMIMigrationInformer keeps the virt-controller call site. The
// migration-phase collector that used this indexer is not registered.
func UpdateVMIMigrationInformer(_ cache.Indexer) {}

func ListMetrics() []operatormetrics.Metric {
	return operatormetrics.ListMetrics()
}

func PhaseTransitionTimeBuckets() []float64 {
	return []float64{
		0.5 * time.Second.Seconds(),
		1 * time.Second.Seconds(),
		2 * time.Second.Seconds(),
		5 * time.Second.Seconds(),
		10 * time.Second.Seconds(),
		20 * time.Second.Seconds(),
		30 * time.Second.Seconds(),
		40 * time.Second.Seconds(),
		50 * time.Second.Seconds(),
		60 * time.Second.Seconds(),
		90 * time.Second.Seconds(),
		2 * time.Minute.Seconds(),
		3 * time.Minute.Seconds(),
		5 * time.Minute.Seconds(),
		10 * time.Minute.Seconds(),
		20 * time.Minute.Seconds(),
		30 * time.Minute.Seconds(),
		1 * time.Hour.Seconds(),
	}
}

func getTransitionTimeSeconds(oldTime, newTime *metav1.Time) (float64, error) {
	if newTime == nil || oldTime == nil {
		// no phase transition timestamp found
		return 0.0, fmt.Errorf("missing phase transition timestamp, newTime: %v, oldTime: %v", newTime, oldTime)
	}

	diffSeconds := newTime.Time.Sub(oldTime.Time).Seconds()

	// when transitions are very fast, we can encounter time skew. Make 0 the floor
	if diffSeconds < 0 {
		diffSeconds = 0.0
	}

	return diffSeconds, nil
}
