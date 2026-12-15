package node

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	coordinationv1 "k8s.io/api/coordination/v1"
	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/workqueue"

	virtv1 "kubevirt.io/api/core/v1"
	"kubevirt.io/client-go/kubecli"
	"kubevirt.io/client-go/log"

	"kubevirt.io/kubevirt/pkg/apimachinery/patch"
	"kubevirt.io/kubevirt/pkg/controller"
	"kubevirt.io/kubevirt/pkg/util/heartbeatlease"
	"kubevirt.io/kubevirt/pkg/util/lookup"
	virtconfig "kubevirt.io/kubevirt/pkg/virt-config"
)

const (
	// NodeUnresponsiveReason is in various places as reason to indicate that
	// an action was taken because virt-handler became unresponsive.
	NodeUnresponsiveReason = "NodeUnresponsive"
)

var errLeaseCacheNotReady = errors.New("heartbeat lease cache is not synced")

type heartbeatSignal int

const (
	heartbeatMissing heartbeatSignal = iota
	heartbeatFresh
	heartbeatStale
)

// Controller is the main Controller struct.
type Controller struct {
	clientset        kubecli.KubevirtClient
	Queue            workqueue.TypedRateLimitingInterface[string]
	nodeStore        cache.Store
	vmiStore         cache.Store
	leaseStore       cache.Store
	recorder         record.EventRecorder
	namespace        string
	clusterConfig    *virtconfig.ClusterConfig
	heartBeatTimeout time.Duration
	recheckInterval  time.Duration
	hasSynced        func() bool
	leaseSynced      func() bool

	mu               sync.Mutex
	leaseGate        bool
	suppressUntil    time.Time
	suppressionRetry *time.Timer
}

// NewController creates a new instance of the NodeController struct.
func NewController(clientset kubecli.KubevirtClient, nodeInformer cache.SharedIndexInformer, vmiInformer cache.SharedIndexInformer, leaseInformer cache.SharedIndexInformer, namespace string, clusterConfig *virtconfig.ClusterConfig, recorder record.EventRecorder) (*Controller, error) {
	c := &Controller{
		clientset: clientset,
		Queue: workqueue.NewTypedRateLimitingQueueWithConfig[string](
			workqueue.DefaultTypedControllerRateLimiter[string](),
			workqueue.TypedRateLimitingQueueConfig[string]{Name: "virt-controller-node"},
		),
		nodeStore:        nodeInformer.GetStore(),
		vmiStore:         vmiInformer.GetStore(),
		recorder:         recorder,
		namespace:        namespace,
		clusterConfig:    clusterConfig,
		heartBeatTimeout: 5 * time.Minute,
		recheckInterval:  1 * time.Minute,
	}
	if leaseInformer != nil {
		c.leaseStore = leaseInformer.GetStore()
		c.leaseSynced = leaseInformer.HasSynced
	} else {
		c.leaseSynced = func() bool { return false }
	}

	c.hasSynced = func() bool {
		synced := nodeInformer.HasSynced() && vmiInformer.HasSynced()
		if leaseInformer != nil {
			synced = synced && leaseInformer.HasSynced()
		}
		return synced
	}

	// Lease renewals are not enqueued. A renew does not make a dead handler
	// visible any sooner, and at 1000 nodes it would add about 10 reconciles
	// per second. Expiry has no watch event either. recheckInterval covers both.
	if clusterConfig != nil {
		c.leaseGate = clusterConfig.HeartbeatLeaseEnabled()
		clusterConfig.SetConfigModifiedCallback(c.onConfigChange)
	}

	_, err := nodeInformer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    c.addNode,
		DeleteFunc: c.deleteNode,
		UpdateFunc: c.updateNode,
	})
	if err != nil {
		return nil, err
	}

	_, err = vmiInformer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    c.addVirtualMachine,
		DeleteFunc: func(_ interface{}) { /* nothing to do */ },
		UpdateFunc: c.updateVirtualMachine,
	})
	if err != nil {
		return nil, err
	}

	return c, nil
}

func (c *Controller) addNode(obj interface{}) {
	c.enqueueNode(obj)
}

func (c *Controller) deleteNode(obj interface{}) {
	c.enqueueNode(obj)
}

func (c *Controller) updateNode(_, curr interface{}) {
	c.enqueueNode(curr)
}

func (c *Controller) enqueueNode(obj interface{}) {
	logger := log.Log
	node := obj.(*v1.Node)
	key, err := controller.KeyFunc(node)
	if err != nil {
		logger.Object(node).Reason(err).Error("Failed to extract key from node.")
		return
	}
	c.Queue.Add(key)
}

func (c *Controller) addVirtualMachine(obj interface{}) {
	vmi := obj.(*virtv1.VirtualMachineInstance)
	if vmi.Status.NodeName != "" {
		c.Queue.Add(vmi.Status.NodeName)
	}
}

func (c *Controller) updateVirtualMachine(_, curr interface{}) {
	currVMI := curr.(*virtv1.VirtualMachineInstance)
	if currVMI.Status.NodeName != "" {
		c.Queue.Add(currVMI.Status.NodeName)
	}
}

// Run runs the passed in NodeController.
func (c *Controller) Run(threadiness int, stopCh <-chan struct{}) {
	defer controller.HandlePanic()
	defer c.Queue.ShutDown()
	log.Log.Info("Starting node controller.")

	// Wait for cache sync before we start the node controller
	cache.WaitForCacheSync(stopCh, c.hasSynced)

	// The config callback can run before this sync. Decide the suppression
	// deadline from a synced Lease cache before any node is reconciled.
	c.onConfigChange()

	// Start the actual work
	for i := 0; i < threadiness; i++ {
		go wait.Until(c.runWorker, time.Second, stopCh)
	}

	<-stopCh
	log.Log.Info("Stopping node controller.")
}

func (c *Controller) runWorker() {
	for c.Execute() {
	}
}

// Execute runs commands from the controller queue, if there is
// an error it requeues the command. Returns false if the queue
// is empty.
func (c *Controller) Execute() bool {
	key, quit := c.Queue.Get()
	if quit {
		return false
	}
	defer c.Queue.Done(key)
	err := c.execute(key)

	if err != nil {
		log.Log.Reason(err).Infof("reenqueuing node %v", key)
		c.Queue.AddRateLimited(key)
	} else {
		log.Log.V(4).Infof("processed node %v", key)
		c.Queue.Forget(key)
	}
	return true
}

func (c *Controller) execute(key string) error {
	logger := log.DefaultLogger()

	obj, nodeExists, err := c.nodeStore.GetByKey(key)
	if err != nil {
		return err
	}

	var node *v1.Node
	var nodeName string
	if nodeExists {
		node = obj.(*v1.Node)
		nodeName = node.Name
		logger = logger.Object(node)
	} else {
		namespace, name, err := cache.SplitMetaNamespaceKey(key)
		if err == nil {
			params := []string{}
			if namespace != "" {
				params = append(params, "namespace", namespace)

			}
			params = append(params, "name", name)
			params = append(params, "kind", "Node")
			logger = logger.With(params)
			nodeName = name
		}
		if nodeName == "" {
			nodeName = key
		}
		if err := c.deleteHeartbeatLease(nodeName); err != nil {
			return err
		}
	}

	unresponsive, err := c.isNodeUnresponsive(node)
	if err != nil {
		logger.Reason(err).Error("Failed to determine if node is responsive")
		c.requeueIfExists(key, node)
		return nil
	}

	if unresponsive {
		if nodeIsSchedulable(node) {
			if err := c.markNodeAsUnresponsive(node, logger); err != nil {
				return err
			}
		}

		err = c.checkNodeForOrphanedAndErroredVMIs(key, node, logger)
		if err != nil {
			return err
		}
	}

	c.requeueIfExists(key, node)

	return nil
}

func nodeIsSchedulable(node *v1.Node) bool {
	if node == nil {
		return false
	}

	return node.Labels[virtv1.NodeSchedulable] == "true"
}

func (c *Controller) checkNodeForOrphanedAndErroredVMIs(nodeName string, node *v1.Node, logger *log.FilteredLogger) error {
	vmis, err := lookup.ActiveVirtualMachinesOnNode(c.clientset, nodeName)
	if err != nil {
		logger.Reason(err).Error("Failed fetching vmis for node")
		return err
	}

	if len(vmis) == 0 {
		c.requeueIfExists(nodeName, node)
		return nil
	}

	err = c.createEventIfNodeHasOrphanedVMIs(node, vmis)
	if err != nil {
		logger.Reason(err).Error("checking virt-handler for node")
		return err
	}

	return c.checkVirtLauncherPodsAndUpdateVMIStatus(nodeName, vmis, logger)
}

func (c *Controller) checkVirtLauncherPodsAndUpdateVMIStatus(nodeName string, vmis []*virtv1.VirtualMachineInstance, logger *log.FilteredLogger) error {
	pods, err := c.alivePodsOnNode(nodeName)
	if err != nil {
		logger.Reason(err).Error("Failed fetch pods for node")
		return err
	}

	vmis = filterStuckVirtualMachinesWithoutPods(vmis, pods)

	return c.updateVMIWithFailedStatus(vmis, logger)
}

func (c *Controller) updateVMIWithFailedStatus(vmis []*virtv1.VirtualMachineInstance, logger *log.FilteredLogger) error {
	errs := []string{}
	// Do sequential updates, we don't want to create update storms in situations where something might already be wrong
	for _, vmi := range vmis {
		err := c.createAndApplyFailedVMINodeUnresponsivePatch(vmi, logger)
		if err != nil {
			errs = append(errs, fmt.Sprintf("failed to move vmi %s in namespace %s to final state: %v", vmi.Name, vmi.Namespace, err))
		}
	}

	if len(errs) > 0 {
		return fmt.Errorf("%v", strings.Join(errs, "; "))
	}

	return nil
}

func (c *Controller) createAndApplyFailedVMINodeUnresponsivePatch(vmi *virtv1.VirtualMachineInstance, logger *log.FilteredLogger) error {
	c.recorder.Event(vmi, v1.EventTypeNormal, NodeUnresponsiveReason, fmt.Sprintf("virt-handler on node %s is not responsive, marking VMI as failed", vmi.Status.NodeName))
	logger.V(2).Infof("Moving vmi %s in namespace %s on unresponsive node to failed state", vmi.Name, vmi.Namespace)

	patchBytes, err := patch.New(patch.WithReplace("/status/phase", virtv1.Failed),
		patch.WithAdd("/status/reason", NodeUnresponsiveReason)).GeneratePayload()
	if err != nil {
		return err
	}
	_, err = c.clientset.VirtualMachineInstance(vmi.Namespace).Patch(context.Background(), vmi.Name, types.JSONPatchType, patchBytes, metav1.PatchOptions{})
	if err != nil {
		logger.Reason(err).Errorf("Failed to move vmi %s in namespace %s to final state", vmi.Name, vmi.Namespace)
		return err
	}

	return nil
}

func (c *Controller) requeueIfExists(key string, node *v1.Node) {
	if node == nil {
		return
	}

	c.Queue.AddAfter(key, c.recheckInterval)
}

func (c *Controller) markNodeAsUnresponsive(node *v1.Node, logger *log.FilteredLogger) error {
	c.recorder.Event(node, v1.EventTypeNormal, NodeUnresponsiveReason, "virt-handler is not responsive, marking node as unresponsive")
	logger.V(4).Infof("Marking node %s as unresponsive", node.Name)

	data := []byte(fmt.Sprintf(`{"metadata": { "labels": {"%s": "false"}}}`, virtv1.NodeSchedulable))
	_, err := c.clientset.CoreV1().Nodes().Patch(context.Background(), node.Name, types.StrategicMergePatchType, data, metav1.PatchOptions{})
	if err != nil {
		logger.Reason(err).Error("Failed to mark node as unschedulable")
		return fmt.Errorf("failed to mark node %s as unschedulable: %v", node.Name, err)
	}

	return nil
}

func (c *Controller) createEventIfNodeHasOrphanedVMIs(node *v1.Node, vmis []*virtv1.VirtualMachineInstance) error {
	// node is not running any vmis so we don't need to check anything else
	if len(vmis) == 0 || node == nil {
		return nil
	}

	// query for a virt-handler pod on the node
	handlerNodeSelector := fields.ParseSelectorOrDie("spec.nodeName=" + node.GetName())
	virtHandlerSelector := fields.ParseSelectorOrDie("kubevirt.io=virt-handler")
	pods, err := c.clientset.CoreV1().Pods(v1.NamespaceAll).List(context.Background(), metav1.ListOptions{
		FieldSelector: handlerNodeSelector.String(),
		LabelSelector: virtHandlerSelector.String(),
	})

	if err != nil {
		return err
	}

	// node is running the virt-handler
	if len(pods.Items) != 0 {
		return nil
	}

	running, err := checkDaemonSetStatus(c.clientset, virtHandlerSelector)
	if err != nil {
		return err
	}

	// the virt-handler DaemonsSet is not running as expect so we can't know for sure
	// if a virt-handler pod will be ran on this node
	if !running {
		c.requeueIfExists(node.GetName(), node)
		return nil
	}

	c.recorder.Event(node, v1.EventTypeWarning, NodeUnresponsiveReason, "virt-handler is not present, there are orphaned vmis on this node. Run virt-handler on this node to migrate or remove them.")

	return nil
}

func checkDaemonSetStatus(clientset kubecli.KubevirtClient, selector fields.Selector) (bool, error) {
	dss, err := clientset.AppsV1().DaemonSets(v1.NamespaceAll).List(context.Background(), metav1.ListOptions{
		LabelSelector: selector.String(),
	})

	if err != nil {
		return false, err
	}

	if len(dss.Items) != 1 {
		return false, fmt.Errorf("shouuld only be running one virt-handler DaemonSet")
	}

	ds := dss.Items[0]
	desired, scheduled, ready := ds.Status.DesiredNumberScheduled, ds.Status.CurrentNumberScheduled, ds.Status.NumberReady
	if desired != scheduled && desired != ready {
		return false, nil
	}

	return true, nil
}

func (c *Controller) alivePodsOnNode(nodeName string) ([]*v1.Pod, error) {
	handlerNodeSelector := fields.ParseSelectorOrDie("spec.nodeName=" + nodeName)
	list, err := c.clientset.CoreV1().Pods(v1.NamespaceAll).List(context.Background(), metav1.ListOptions{
		FieldSelector: handlerNodeSelector.String(),
	})
	if err != nil {
		return nil, err
	}

	pods := []*v1.Pod{}

	for i := range list.Items {
		pod := &list.Items[i]
		if controllerRef := metav1.GetControllerOf(pod); !isControlledByVMI(controllerRef) {
			continue
		}

		// Some pods get stuck in a pending Termination during shutdown
		// due to virt-handler not being available to unmount container disk
		// mount propagation. A pod with all containers terminated is not
		// considered alive
		allContainersTerminated := false
		if len(pod.Status.ContainerStatuses) > 0 {
			allContainersTerminated = true
			for _, status := range pod.Status.ContainerStatuses {
				if status.State.Terminated == nil {
					allContainersTerminated = false
					break
				}
			}
		}

		phase := pod.Status.Phase
		toAppendPod := !allContainersTerminated && phase != v1.PodFailed && phase != v1.PodSucceeded
		if toAppendPod {
			pods = append(pods, pod)
			continue
		}
	}
	return pods, nil
}

func filterStuckVirtualMachinesWithoutPods(vmis []*virtv1.VirtualMachineInstance, pods []*v1.Pod) []*virtv1.VirtualMachineInstance {
	podsPerNamespace := map[string]map[string]*v1.Pod{}

	for _, pod := range pods {
		podsForVMI, ok := podsPerNamespace[pod.Namespace]
		if !ok {
			podsForVMI = map[string]*v1.Pod{}
		}
		if controllerRef := metav1.GetControllerOf(pod); isControlledByVMI(controllerRef) {
			podsForVMI[string(controllerRef.UID)] = pod
			podsPerNamespace[pod.Namespace] = podsForVMI
		}
	}

	filtered := []*virtv1.VirtualMachineInstance{}
	for _, vmi := range vmis {
		if podsForVMI, exists := podsPerNamespace[vmi.Namespace]; exists {
			if _, exists := podsForVMI[string(vmi.UID)]; exists {
				continue
			}
		}
		filtered = append(filtered, vmi)
	}

	return filtered
}

func isControlledByVMI(controllerRef *metav1.OwnerReference) bool {
	return controllerRef != nil && controllerRef.Kind == virtv1.VirtualMachineInstanceGroupVersionKind.Kind
}

func (c *Controller) onConfigChange() {
	if c.clusterConfig == nil {
		return
	}
	if c.clusterConfig.HeartbeatLeaseEnabled() {
		c.setLeaseGate(true)
		c.stopSuppressionRetry()
		return
	}
	// The callback often runs before the Lease informer has synced. An
	// unsynced cache is not an empty set of Leases. Look again, and do not
	// decide yet. Run calls this again after sync, before workers start.
	if c.leaseStore == nil || c.leaseSynced == nil || !c.leaseSynced() {
		c.scheduleSuppressionRetry()
		return
	}
	// The live config is already off. Keep using Leases until a deadline is
	// stored, so a stale annotation cannot mark a node while the write is
	// still failing. A new leader does not invent a deadline unless a
	// heartbeat Lease is still fresh.
	c.mu.Lock()
	wasEnabled := c.leaseGate
	c.mu.Unlock()
	needsDeadline := wasEnabled || c.freshHeartbeatLeasePresent()
	if !needsDeadline || c.suppressed() {
		c.setLeaseGate(false)
		c.stopSuppressionRetry()
		return
	}
	if err := c.writeSuppressionLease(); err != nil {
		log.Log.Reason(err).Error("Failed to store the heartbeat suppression deadline")
		c.setLeaseGate(true)
		c.scheduleSuppressionRetry()
		return
	}
	c.setLeaseGate(false)
	c.stopSuppressionRetry()
}

func (c *Controller) setLeaseGate(enabled bool) {
	c.mu.Lock()
	c.leaseGate = enabled
	c.mu.Unlock()
}

func (c *Controller) scheduleSuppressionRetry() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.suppressionRetry != nil {
		return
	}
	c.suppressionRetry = time.AfterFunc(time.Second, func() {
		c.mu.Lock()
		c.suppressionRetry = nil
		c.mu.Unlock()
		c.onConfigChange()
	})
}

func (c *Controller) stopSuppressionRetry() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.suppressionRetry != nil {
		c.suppressionRetry.Stop()
		c.suppressionRetry = nil
	}
}

// useLeaseSignals reports whether liveness still considers heartbeat Leases.
// The config can flip off before the suppression deadline is stored. leaseGate
// stays set through that gap, including the retry.
func (c *Controller) useLeaseSignals() bool {
	if c.heartbeatLeaseEnabled() {
		return true
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.leaseGate
}

func (c *Controller) freshHeartbeatLeasePresent() bool {
	if c.leaseStore == nil || c.leaseSynced == nil || !c.leaseSynced() {
		return false
	}
	for _, obj := range c.leaseStore.List() {
		lease, ok := obj.(*coordinationv1.Lease)
		if !ok || lease.Namespace != c.namespace || !heartbeatlease.IsHeartbeatName(lease.Name) {
			continue
		}
		if c.leaseObjectSignal(lease) == heartbeatFresh {
			return true
		}
	}
	return false
}

func (c *Controller) heartbeatLeaseEnabled() bool {
	if c.clusterConfig == nil {
		return false
	}
	return c.clusterConfig.HeartbeatLeaseEnabled()
}

func (c *Controller) writeSuppressionLease() error {
	if c.namespace == "" {
		return fmt.Errorf("heartbeat suppression lease has no namespace")
	}
	deadline := time.Now().Add(c.heartBeatTimeout).UTC()
	stamp := deadline.Format(time.RFC3339Nano)
	annotations := map[string]string{
		heartbeatlease.SuppressUntilAnnotation: stamp,
	}
	data, err := json.Marshal(map[string]any{
		"metadata": map[string]any{
			"annotations": annotations,
		},
	})
	if err != nil {
		return err
	}
	name := heartbeatlease.SuppressionLeaseName
	_, err = c.clientset.CoordinationV1().Leases(c.namespace).Patch(context.Background(), name, types.MergePatchType, data, metav1.PatchOptions{})
	if apierrors.IsNotFound(err) {
		lease := &coordinationv1.Lease{
			ObjectMeta: metav1.ObjectMeta{
				Name:        name,
				Namespace:   c.namespace,
				Annotations: annotations,
			},
		}
		_, err = c.clientset.CoordinationV1().Leases(c.namespace).Create(context.Background(), lease, metav1.CreateOptions{})
		if apierrors.IsAlreadyExists(err) {
			_, err = c.clientset.CoordinationV1().Leases(c.namespace).Patch(context.Background(), name, types.MergePatchType, data, metav1.PatchOptions{})
		}
	}
	if err != nil {
		return err
	}
	c.mu.Lock()
	if deadline.After(c.suppressUntil) {
		c.suppressUntil = deadline
	}
	c.mu.Unlock()
	return nil
}

func (c *Controller) suppressed() bool {
	if c.heartbeatLeaseEnabled() {
		return false
	}
	deadline := c.suppressionDeadline()
	return !deadline.IsZero() && time.Now().Before(deadline)
}

func (c *Controller) suppressionDeadline() time.Time {
	c.mu.Lock()
	local := c.suppressUntil
	c.mu.Unlock()
	fromLease := c.leaseSuppressionDeadline()
	if fromLease.After(local) {
		return fromLease
	}
	return local
}

func (c *Controller) leaseSuppressionDeadline() time.Time {
	lease, exists, err := c.lookupLease(heartbeatlease.SuppressionLeaseName)
	if err != nil || !exists || lease.Annotations == nil {
		return time.Time{}
	}
	raw := lease.Annotations[heartbeatlease.SuppressUntilAnnotation]
	if raw == "" {
		return time.Time{}
	}
	deadline, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		deadline, err = time.Parse(time.RFC3339, raw)
		if err != nil {
			return time.Time{}
		}
	}
	return deadline
}

func (c *Controller) lookupLease(name string) (*coordinationv1.Lease, bool, error) {
	if c.leaseStore == nil || c.namespace == "" || name == "" {
		return nil, false, nil
	}
	obj, exists, err := c.leaseStore.GetByKey(c.namespace + "/" + name)
	if err != nil || !exists {
		return nil, false, err
	}
	lease, ok := obj.(*coordinationv1.Lease)
	if !ok {
		return nil, false, fmt.Errorf("unexpected object %T in lease store", obj)
	}
	return lease, true, nil
}

// deleteHeartbeatLease removes this node's heartbeat Leases. A generated
// kubevirt-hb- Lease is matched by kubevirt.io/node. The canonical name is
// also removed when its annotation is empty or names this node. A canonical
// Lease annotated for a different node is left in place.
func (c *Controller) deleteHeartbeatLease(nodeName string) error {
	if c.namespace == "" || nodeName == "" {
		return nil
	}
	names := map[string]struct{}{}
	for _, lease := range c.heartbeatLeasesFor(nodeName) {
		names[lease.Name] = struct{}{}
	}
	if heartbeatlease.Fits(nodeName) {
		canonical := heartbeatlease.Name(nodeName)
		lease, exists, err := c.lookupLease(canonical)
		if err != nil {
			return err
		}
		if exists {
			ann := lease.Annotations[heartbeatlease.NodeAnnotation]
			if ann == "" || ann == nodeName {
				names[canonical] = struct{}{}
			}
		}
	}

	var firstErr error
	for name := range names {
		err := c.clientset.CoordinationV1().Leases(c.namespace).Delete(context.Background(), name, metav1.DeleteOptions{})
		if apierrors.IsNotFound(err) || err == nil {
			continue
		}
		if firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// leaseSignal reports this node's heartbeat Lease. Any fresh match wins.
// The object name is not enough: the annotation has to name this node.
func (c *Controller) leaseSignal(nodeName string) heartbeatSignal {
	matches := c.heartbeatLeasesFor(nodeName)
	if len(matches) == 0 {
		return heartbeatMissing
	}
	for _, lease := range matches {
		if c.leaseObjectSignal(lease) == heartbeatFresh {
			return heartbeatFresh
		}
	}
	return heartbeatStale
}

// heartbeatLeasesFor returns heartbeat Leases whose kubevirt.io/node
// annotation is nodeName. A Lease named like this node but annotated for
// another node does not count.
func (c *Controller) heartbeatLeasesFor(nodeName string) []*coordinationv1.Lease {
	if c.leaseStore == nil || nodeName == "" {
		return nil
	}
	var matches []*coordinationv1.Lease
	for _, obj := range c.leaseStore.List() {
		lease, ok := obj.(*coordinationv1.Lease)
		if !ok || lease.Namespace != c.namespace || !heartbeatlease.IsHeartbeatName(lease.Name) {
			continue
		}
		if lease.Annotations[heartbeatlease.NodeAnnotation] != nodeName {
			continue
		}
		matches = append(matches, lease)
	}
	return matches
}

func (c *Controller) leaseObjectSignal(lease *coordinationv1.Lease) heartbeatSignal {
	if lease.Spec.RenewTime == nil || lease.Spec.RenewTime.Time.Before(time.Now().Add(-c.heartBeatTimeout)) {
		return heartbeatStale
	}
	return heartbeatFresh
}

func annotationSignal(node *v1.Node, timeout time.Duration) (heartbeatSignal, error) {
	if node == nil {
		return heartbeatMissing, nil
	}
	raw, exists := node.Annotations[virtv1.VirtHandlerHeartbeat]
	if !exists || raw == "" {
		return heartbeatMissing, nil
	}
	timestamp := metav1.Time{}
	if err := json.Unmarshal([]byte(`"`+raw+`"`), &timestamp); err != nil {
		return heartbeatStale, err
	}
	if timestamp.Time.Before(time.Now().Add(-timeout)) {
		return heartbeatStale, nil
	}
	return heartbeatFresh, nil
}

func (c *Controller) isNodeUnresponsive(node *v1.Node) (bool, error) {
	if node == nil {
		return true, nil
	}
	annotation, annErr := annotationSignal(node, c.heartBeatTimeout)
	if !c.useLeaseSignals() {
		if c.suppressed() {
			return false, nil
		}
		if annErr != nil {
			return false, annErr
		}
		return annotation == heartbeatStale, nil
	}
	if c.leaseSynced == nil || !c.leaseSynced() {
		return false, errLeaseCacheNotReady
	}
	lease := c.leaseSignal(node.Name)
	if annotation == heartbeatFresh || lease == heartbeatFresh {
		return false, nil
	}
	// A value that is not a timestamp is already heartbeatStale. Count it.
	// The current flow, above, still returns the parse error and does not mark.
	present := 0
	stale := 0
	if annotation != heartbeatMissing {
		present++
		if annotation == heartbeatStale {
			stale++
		}
	}
	if lease != heartbeatMissing {
		present++
		if lease == heartbeatStale {
			stale++
		}
	}
	if present == 0 {
		return false, nil
	}
	return stale == present, nil
}
