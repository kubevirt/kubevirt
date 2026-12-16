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

package heartbeat

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	coordinationv1 "k8s.io/api/coordination/v1"
	k8sv1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	coordcli "k8s.io/client-go/kubernetes/typed/coordination/v1"
	k8scli "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/retry"

	v1 "kubevirt.io/api/core/v1"
	"kubevirt.io/client-go/log"

	virtwait "kubevirt.io/kubevirt/pkg/apimachinery/wait"
	metrics "kubevirt.io/kubevirt/pkg/monitoring/metrics/virt-handler"
	"kubevirt.io/kubevirt/pkg/pointer"
	virtutil "kubevirt.io/kubevirt/pkg/util"
	"kubevirt.io/kubevirt/pkg/util/heartbeatlease"
	virtconfig "kubevirt.io/kubevirt/pkg/virt-config"
	device_manager "kubevirt.io/kubevirt/pkg/virt-handler/device-manager"
)

const failedSetCPUManagerLabelFmt = "failed to set a cpu manager label on host %s"

type HeartBeat struct {
	clientset                 k8scli.CoreV1Interface
	leases                    coordcli.LeaseInterface
	namespace                 string
	nodeStore                 cache.Store
	deviceManagerController   device_manager.DeviceControllerInterface
	clusterConfig             *virtconfig.ClusterConfig
	host                      string
	cpuManagerPaths           []string
	devicePluginPollIntervall time.Duration
	devicePluginWaitTimeout   time.Duration
	// imageHash fingerprints the running virt-handler image; empty if unset.
	imageHash string

	mu           sync.Mutex
	leaseRenewed bool
	// leaseGate is the last observed HeartbeatLease value. The registration
	// callback is not a transition.
	leaseGate bool
	// overflowLeaseName is the kubevirt-hb- Lease this process renews when
	// kubevirt-heartbeat-<node> does not fit in 253 characters.
	overflowLeaseName string
}

func NewHeartBeat(clientset k8scli.CoreV1Interface, deviceManager device_manager.DeviceControllerInterface, clusterConfig *virtconfig.ClusterConfig, host string, kubeletRoot string, leases coordcli.LeaseInterface, namespace string, nodeStore cache.Store) *HeartBeat {
	const cpuManagerOS3Path = virtutil.HostRootMount + "var/lib/origin/openshift.local.volumes/cpu_manager_state"
	// #nosec G304 cpuManagerPath is resolved at construction time from the --kubelet-root flag
	cpuManagerPath := filepath.Join(kubeletRoot, "cpu_manager_state")
	heartbeat := &HeartBeat{
		clientset:               clientset,
		leases:                  leases,
		namespace:               namespace,
		nodeStore:               nodeStore,
		deviceManagerController: deviceManager,
		clusterConfig:           clusterConfig,
		host:                    host,
		// This is a temporary workaround until k8s bug #66525 is resolved
		cpuManagerPaths:           []string{cpuManagerPath, cpuManagerOS3Path},
		devicePluginPollIntervall: 1 * time.Second,
		devicePluginWaitTimeout:   10 * time.Second,
		imageHash:                 virtutil.ImageHashLabelValue(os.Getenv(virtutil.VirtHandlerImageEnvName)),
	}
	if clusterConfig != nil {
		heartbeat.leaseGate = clusterConfig.HeartbeatLeaseEnabled()
		clusterConfig.SetConfigModifiedCallback(heartbeat.onConfigChange)
	}
	return heartbeat
}

func (h *HeartBeat) onConfigChange() {
	enabled := h.clusterConfig.HeartbeatLeaseEnabled()
	h.mu.Lock()
	wasEnabled := h.leaseGate
	h.leaseGate = enabled
	// A later renew failure must not resume the annotation, but turning the
	// gate off and back on starts that rule over. The next successful renew
	// is what drops the annotation again.
	if wasEnabled && !enabled {
		h.leaseRenewed = false
	}
	h.mu.Unlock()
	// Gate off must publish a fresh annotation immediately. Waiting for the
	// next tick would leave the node with a stale annotation and no reader
	// of the Lease. The Lease itself stays.
	if wasEnabled && !enabled {
		_ = h.patchNode(h.schedulableLabel(), h.cpuManagerEnabled(), true)
	}
}

func (h *HeartBeat) Run(heartBeatInterval time.Duration, stopCh chan struct{}) (done chan struct{}) {
	done = make(chan struct{})
	go func() {
		h.heartBeat(heartBeatInterval, stopCh)
		//ensure that the node is getting marked as unschedulable when removed
		h.labelNodeUnschedulable()
		close(done)
	}()
	return done
}

func (h *HeartBeat) heartBeat(heartBeatInterval time.Duration, stopCh chan struct{}) {
	// ensure that the node is synchronized with the actual state
	// especially setting the node to unschedulable if device plugins are not yet ready is very important
	// otherwise workloads get scheduled but are immediately terminated by the kubelet
	h.do()
	// Now wait for 10 seconds for the device plugins  to be initialized
	// This is more than fast enough to be not treated as unschedulable by the cluster
	// and ensures that the cluster gets marked as scheduled as soon as the device plugin is ready
	h.waitForDevicePlugins(stopCh)

	// from now on periodically update the node status
	// This sets the heartbeat to:
	// 1 minute with a 1.2 jitter + the time it takes for the heartbeat function to run (sliding == true).
	// So the amount of time between heartbeats randomly varies between 1min and 2min12sec + the heartbeat function execution time.
	wait.JitterUntil(h.do, heartBeatInterval, 1.2, true, stopCh)
}

// labelNodeUnschedulable runs when the heartbeat loop is asked to stop.
// It sets schedulable=false and leaves the Lease in place. A missing Lease
// is healthy, so deleting it would hide a handler that does not come back.
// With the gate on, it also leaves the heartbeat annotation alone. A fresh
// timestamp would keep the node healthy after renewal has stopped.
func (h *HeartBeat) labelNodeUnschedulable() {
	includeAnnotation := !h.clusterConfig.HeartbeatLeaseEnabled()
	err := retry.OnError(retry.DefaultBackoff, func(err error) bool { return err != nil }, func() error {
		return h.patchNode("false", h.cpuManagerEnabled(), includeAnnotation)
	})

	if err != nil {
		log.Log.Warningf("Failed to set node %s unschedulable", h.host)
	}
}

// waitForDevicePlugins gives the device plugins additional time to successfully connect to the kubelet.
// If the connection can not be established it just delays the heartbeat start for devicePluginWaitTimeout.
func (h *HeartBeat) waitForDevicePlugins(stopCh chan struct{}) {
	_ = virtwait.PollImmediately(h.devicePluginPollIntervall, h.devicePluginWaitTimeout, func(_ context.Context) (done bool, err error) {
		select {
		case <-stopCh:
			return true, nil
		default:
		}
		return h.deviceManagerController.Initialized(), nil
	})
}

func (h *HeartBeat) do() {
	h.renewLease()
	schedulable := h.schedulableLabel()
	cpuManagerEnabled := h.cpuManagerEnabled()
	includeAnnotation := h.includeHeartbeatAnnotation()
	// The annotation is a new timestamp on every write, so it cannot be
	// compared away. Once it is no longer required, skip the Node API call
	// unless a label this handler owns has changed.
	if includeAnnotation || h.labelsDiffer(schedulable, cpuManagerEnabled) {
		if err := h.patchNode(schedulable, cpuManagerEnabled, includeAnnotation); err != nil {
			return
		}
	}

	// A configuration of mediated devices types on this node depends on the existing node labels
	// and a MediatedDevicesConfiguration in KubeVirt CR.
	// When labels change we should initialize a refresh to create/remove mdev types and start/stop
	// relevant device plugins. This operation should be async.
	if !h.clusterConfig.MediatedDevicesHandlingDisabled() {
		h.deviceManagerController.RefreshMediatedDeviceTypes()
	}

	log.DefaultLogger().V(4).Infof("Heartbeat sent")
}

func (h *HeartBeat) schedulableLabel() string {
	if !h.deviceManagerController.Initialized() {
		return "false"
	}
	return "true"
}

// includeHeartbeatAnnotation reports whether this tick must still write
// kubevirt.io/heartbeat. The current flow, without leases, always writes it.
// With heartbeat leases, the annotation stays until the first renew in this
// process succeeds, and it stays while a rollout is in progress. A missing
// permission, or a rollout whose state is not known yet, cannot take a live
// node dark.
func (h *HeartBeat) includeHeartbeatAnnotation() bool {
	if !h.clusterConfig.HeartbeatLeaseEnabled() {
		return true
	}
	if h.rolloutKeepsHeartbeatAnnotation() {
		return true
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return !h.leaseRenewed
}

// rolloutKeepsHeartbeatAnnotation is true until KubeVirt status shows the
// rollout is finished. An empty observed id, an empty target id, or a missing
// CR means the state is unknown, so the annotation stays. The check runs on
// every tick. A renew that already succeeded does not stick through a new
// rollout. Status.Phase stays Deployed across an upgrade, so it is not the
// signal. The ids come from the KubeVirt object, not from the cached
// configuration, which does not carry them.
func (h *HeartBeat) rolloutKeepsHeartbeatAnnotation() bool {
	if h.clusterConfig == nil {
		return true
	}
	kv := h.clusterConfig.GetConfigFromKubeVirtCR()
	if kv == nil {
		return true
	}
	observed := kv.Status.ObservedDeploymentID
	target := kv.Status.TargetDeploymentID
	return observed == "" || target == "" || observed != target
}

func (h *HeartBeat) cpuManagerEnabled() bool {
	if !h.clusterConfig.CPUManagerEnabled() {
		return false
	}
	return h.isCPUManagerEnabled(h.cpuManagerPaths)
}

// labelsDiffer reports whether the Node cache is missing a label virt-handler
// writes. The compared keys are schedulable, cpumanager, and the image hash
// when one is set. A full label map would never match. A missing cache entry
// is a difference, so the patch still goes out.
func (h *HeartBeat) labelsDiffer(schedulable string, cpuManagerEnabled bool) bool {
	node, ok := h.cachedNode()
	if !ok {
		return true
	}
	for key, value := range h.nodeLabels(schedulable, cpuManagerEnabled) {
		if node.Labels[key] != value {
			return true
		}
	}
	return false
}

func (h *HeartBeat) cachedNode() (*k8sv1.Node, bool) {
	if h.nodeStore == nil {
		return nil, false
	}
	obj, exists, err := h.nodeStore.GetByKey(h.host)
	if err != nil || !exists {
		return nil, false
	}
	node, ok := obj.(*k8sv1.Node)
	return node, ok
}

func (h *HeartBeat) patchNode(schedulable string, cpuManagerEnabled bool, includeAnnotation bool) error {
	labelsJSON, err := json.Marshal(h.nodeLabels(schedulable, cpuManagerEnabled))
	if err != nil {
		log.DefaultLogger().Reason(err).Errorf("Can't marshal node labels")
		return err
	}

	var data []byte
	if includeAnnotation {
		now, err := json.Marshal(metav1.Now())
		if err != nil {
			log.DefaultLogger().Reason(err).Errorf("Can't determine date")
			return err
		}
		data = fmt.Appendf(nil, `{"metadata": { "labels": %s, "annotations": {"%s": %s}}}`,
			labelsJSON,
			v1.VirtHandlerHeartbeat, string(now),
		)
	} else {
		data = fmt.Appendf(nil, `{"metadata": { "labels": %s}}`, labelsJSON)
	}
	_, err = h.clientset.Nodes().Patch(context.Background(), h.host, types.StrategicMergePatchType, data, metav1.PatchOptions{})
	if err != nil {
		log.DefaultLogger().Reason(err).Errorf("Can't patch node %s", h.host)
		return err
	}
	return nil
}

// errNodeNotCached means this tick did not create the Lease because the Node
// UID is not in the cache yet. The owner reference is set only on create.
var errNodeNotCached = fmt.Errorf("heartbeat node is not cached")

// renewLease writes this node's heartbeat Lease. A name that fits is
// kubevirt-heartbeat-<node>. A name that does not fit is one kubevirt-hb-
// Lease, created once and then reused. A later failure does not resume the
// annotation: the first success in this process is enough to switch. The
// Lease is not deleted when renewal stops.
func (h *HeartBeat) renewLease() {
	if !h.clusterConfig.HeartbeatLeaseEnabled() {
		return
	}
	if h.leases == nil || h.namespace == "" {
		log.DefaultLogger().Errorf("HeartbeatLease is enabled but virt-handler has no lease client")
		metrics.IncHeartbeatLeaseRenewal(metrics.HeartbeatLeaseRenewalError)
		return
	}

	now := metav1.NewMicroTime(time.Now())
	spec := coordinationv1.LeaseSpec{
		HolderIdentity:       new(h.host),
		LeaseDurationSeconds: pointer.P(heartbeatlease.DurationSeconds),
		RenewTime:            &now,
	}
	data, err := heartbeatLeasePatch(h.host, spec)
	if err != nil {
		log.DefaultLogger().Reason(err).Errorf("Can't marshal heartbeat lease for node %s", h.host)
		metrics.IncHeartbeatLeaseRenewal(metrics.HeartbeatLeaseRenewalError)
		return
	}

	name := heartbeatlease.Name(h.host)
	if heartbeatlease.Fits(h.host) {
		err = h.patchOrCreateLease(name, data, spec)
	} else {
		name, err = h.renewOverflowLease(data, spec)
	}
	if err != nil {
		if err == errNodeNotCached {
			// The annotation stays until a later tick can create the Lease
			// with the Node owner. This is not a failed renew.
			log.DefaultLogger().Infof("Heartbeat lease for node %s waits until the node is cached", h.host)
			return
		}
		log.DefaultLogger().Reason(err).Errorf("Can't renew heartbeat lease %s/%s", h.namespace, name)
		metrics.IncHeartbeatLeaseRenewal(metrics.HeartbeatLeaseRenewalError)
		return
	}

	metrics.IncHeartbeatLeaseRenewal(metrics.HeartbeatLeaseRenewalSuccess)
	h.mu.Lock()
	h.leaseRenewed = true
	if !heartbeatlease.Fits(h.host) && name != "" {
		h.overflowLeaseName = name
	}
	h.mu.Unlock()
}

func heartbeatLeasePatch(nodeName string, spec coordinationv1.LeaseSpec) ([]byte, error) {
	return json.Marshal(map[string]any{
		"metadata": map[string]any{
			"labels": map[string]string{
				heartbeatlease.ComponentLabel: heartbeatlease.ComponentValue,
			},
			"annotations": map[string]string{
				heartbeatlease.NodeAnnotation: nodeName,
			},
		},
		"spec": spec,
	})
}

func (h *HeartBeat) newHeartbeatLease(name, generateName string, spec coordinationv1.LeaseSpec) (*coordinationv1.Lease, bool) {
	owner, ok := h.heartbeatNodeOwner()
	if !ok {
		return nil, false
	}
	return &coordinationv1.Lease{
		ObjectMeta: metav1.ObjectMeta{
			Name:         name,
			GenerateName: generateName,
			Namespace:    h.namespace,
			Labels: map[string]string{
				heartbeatlease.ComponentLabel: heartbeatlease.ComponentValue,
			},
			Annotations: map[string]string{
				heartbeatlease.NodeAnnotation: h.host,
			},
			OwnerReferences: []metav1.OwnerReference{owner},
		},
		Spec: spec,
	}, true
}

// heartbeatNodeOwner is the Node reference set on create. controller is true
// so garbage collection deletes the Lease with the Node. blockOwnerDeletion
// is false so the create does not edit the Node. The renew patch must not
// carry this reference: changing ownerReferences needs delete on the Lease.
func (h *HeartBeat) heartbeatNodeOwner() (metav1.OwnerReference, bool) {
	node, ok := h.cachedNode()
	if !ok || node.UID == "" {
		return metav1.OwnerReference{}, false
	}
	return metav1.OwnerReference{
		APIVersion:         "v1",
		Kind:               "Node",
		Name:               node.Name,
		UID:                node.UID,
		Controller:         pointer.P(true),
		BlockOwnerDeletion: pointer.P(false),
	}, true
}

func (h *HeartBeat) patchOrCreateLease(name string, data []byte, spec coordinationv1.LeaseSpec) error {
	_, err := h.leases.Patch(context.Background(), name, types.MergePatchType, data, metav1.PatchOptions{})
	if errors.IsNotFound(err) {
		lease, ok := h.newHeartbeatLease(name, "", spec)
		if !ok {
			return errNodeNotCached
		}
		_, err = h.leases.Create(context.Background(), lease, metav1.CreateOptions{})
		if errors.IsAlreadyExists(err) {
			_, err = h.leases.Patch(context.Background(), name, types.MergePatchType, data, metav1.PatchOptions{})
		}
	}
	return err
}

// renewOverflowLease renews one kubevirt-hb- Lease for this node. The name is
// remembered after the first success. A restart lists the labeled Leases and
// reuses one whose annotation is this node. Several matches renew the first
// name in sorted order, so the choice stays stable.
func (h *HeartBeat) renewOverflowLease(data []byte, spec coordinationv1.LeaseSpec) (string, error) {
	name := h.cachedOverflowLeaseName()
	if name == "" {
		found, err := h.findOverflowLease()
		if err != nil {
			return "", err
		}
		name = found
	}
	if name != "" {
		_, err := h.leases.Patch(context.Background(), name, types.MergePatchType, data, metav1.PatchOptions{})
		if err == nil {
			return name, nil
		}
		if !errors.IsNotFound(err) {
			return name, err
		}
		h.clearOverflowLeaseName()
	}

	created, err := h.createOverflowLease(spec)
	if err != nil {
		return heartbeatlease.LongNamePrefix, err
	}
	return created.Name, nil
}

func (h *HeartBeat) createOverflowLease(spec coordinationv1.LeaseSpec) (*coordinationv1.Lease, error) {
	lease, ok := h.newHeartbeatLease("", heartbeatlease.LongNamePrefix, spec)
	if !ok {
		return nil, errNodeNotCached
	}
	created, err := h.leases.Create(context.Background(), lease, metav1.CreateOptions{})
	if errors.IsAlreadyExists(err) {
		lease, ok = h.newHeartbeatLease("", heartbeatlease.LongNamePrefix, spec)
		if !ok {
			return nil, errNodeNotCached
		}
		created, err = h.leases.Create(context.Background(), lease, metav1.CreateOptions{})
	}
	if err != nil {
		return nil, err
	}
	if created == nil || created.Name == "" {
		return nil, fmt.Errorf("heartbeat lease create returned an empty name")
	}
	return created, nil
}

func (h *HeartBeat) findOverflowLease() (string, error) {
	selector := heartbeatlease.ComponentLabel + "=" + heartbeatlease.ComponentValue
	list, err := h.leases.List(context.Background(), metav1.ListOptions{LabelSelector: selector})
	if err != nil {
		return "", err
	}
	var names []string
	for i := range list.Items {
		lease := &list.Items[i]
		if !strings.HasPrefix(lease.Name, heartbeatlease.LongNamePrefix) {
			continue
		}
		if lease.Annotations[heartbeatlease.NodeAnnotation] != h.host {
			continue
		}
		names = append(names, lease.Name)
	}
	sort.Strings(names)
	if len(names) == 0 {
		return "", nil
	}
	return names[0], nil
}

func (h *HeartBeat) cachedOverflowLeaseName() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.overflowLeaseName
}

func (h *HeartBeat) clearOverflowLeaseName() {
	h.mu.Lock()
	h.overflowLeaseName = ""
	h.mu.Unlock()
}

// nodeLabels returns the labels virt-handler maintains on its own node.
func (h *HeartBeat) nodeLabels(schedulable string, cpuManagerEnabled bool) map[string]string {
	labels := map[string]string{
		v1.NodeSchedulable: schedulable,
		v1.CPUManager:      strconv.FormatBool(cpuManagerEnabled),
	}
	if h.imageHash != "" {
		labels[v1.VirtHandlerImageHashLabel] = h.imageHash
	}
	return labels
}

func (h *HeartBeat) isCPUManagerEnabled(cpuManagerPaths []string) bool {
	var cpuManagerOptions map[string]any
	cpuManagerPath, err := detectCPUManagerFile(cpuManagerPaths)
	if err != nil {
		log.DefaultLogger().Reason(err).Errorf(failedSetCPUManagerLabelFmt, h.host)
		return false
	}
	// #nosec No risk for path injection. cpuManagerPath is composed of static values from pkg/util
	content, err := os.ReadFile(cpuManagerPath)
	if err != nil {
		log.DefaultLogger().Reason(err).Errorf(failedSetCPUManagerLabelFmt, h.host)
		return false
	}

	err = json.Unmarshal(content, &cpuManagerOptions)
	if err != nil {
		log.DefaultLogger().Reason(err).Errorf(failedSetCPUManagerLabelFmt, h.host)
		return false
	}

	if v, ok := cpuManagerOptions["policyName"]; ok && v == "static" {
		log.DefaultLogger().V(4).Infof("Node has CPU Manager running")
		return true
	} else {
		log.DefaultLogger().V(4).Infof("Node has CPU Manager not runnning")
		return false
	}
}

func detectCPUManagerFile(cpuManagerPaths []string) (string, error) {
	for _, path := range cpuManagerPaths {
		if _, err := os.Stat(path); err == nil {
			return path, nil
		}
	}
	return "", fmt.Errorf("no cpumanager policy file found")
}
