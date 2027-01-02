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

package migration

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/opencontainers/selinux/go-selinux"

	k8sv1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	v1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/utils/trace"

	"kubevirt.io/kubevirt/pkg/apimachinery/patch"
	"kubevirt.io/kubevirt/pkg/tpm"
	"kubevirt.io/kubevirt/pkg/util"

	virtconfig "kubevirt.io/kubevirt/pkg/virt-config"

	backupv1 "kubevirt.io/api/backup/v1beta1"
	virtv1 "kubevirt.io/api/core/v1"
	"kubevirt.io/api/migrations/v1alpha1"
	"kubevirt.io/client-go/kubecli"
	"kubevirt.io/client-go/log"

	"kubevirt.io/kubevirt/pkg/controller"
	workqueuemetrics "kubevirt.io/kubevirt/pkg/monitoring/metrics/common/workqueue"
	backendstorage "kubevirt.io/kubevirt/pkg/storage/backend-storage"
	storagetypes "kubevirt.io/kubevirt/pkg/storage/types"
	migrationsutil "kubevirt.io/kubevirt/pkg/util/migrations"
	traceUtils "kubevirt.io/kubevirt/pkg/util/trace"
	"kubevirt.io/kubevirt/pkg/virt-controller/services"
	operatorutil "kubevirt.io/kubevirt/pkg/virt-operator/util"

	"sigs.k8s.io/controller-runtime/pkg/controller/priorityqueue"
)

const (
	failedToProcessDeleteNotificationErrMsg   = "Failed to process delete notification"
	successfulUpdatePodDisruptionBudgetReason = "SuccessfulUpdate"
	failedUpdatePodDisruptionBudgetReason     = "FailedUpdate"
	failedGetAttractionPodsFmt                = "failed to get attachment pods: %v"
	migrationBlockedByBackupAbortingMsgFmt    = "Aborting backup %s for system-critical migration"
	migrationBlockedByBackupWaitingMsgFmt     = "Waiting for backup %s to complete"
)

const vmiPodIndex = "vmiPodIndex"

// This is the timeout used when a target pod is stuck in
// a pending unschedulable state.
const defaultUnschedulablePendingTimeoutSeconds = int64(60 * 5)

// This is how many finalized migration objects left in
// the system before we begin garbage collecting the oldest
// migration objects
const defaultFinalizedMigrationGarbageCollectionBuffer = 5

// This catch-all timeout is used when a target pod is stuck in
// the pending phase for any reason. The theory behind this timeout
// being longer than the unschedulable timeout is that we don't necessarily
// know all the reasons a pod will be stuck in pending for an extended
// period of time, so we want to make this timeout long enough that it doesn't
// cause the migration to fail when it could have reasonably succeeded.
const defaultCatchAllPendingTimeoutSeconds = int64(60 * 15)

// This controller is driven by a priority queue, so that proper attention is
// given to active migrations. When a pending migration gets re-enqueued for
// capacity reasons, we need to ensure it doesn't get re-processed as long as
// capacity hasn't freed up, or it will delay processing of active migrations.
// The informer will preserve priorities above 0 but bump negative ones to 0.

var migrationBackoffError = errors.New(controller.MigrationBackoffReason)

type templateService interface {
	RenderMigrationManifest(vmi *virtv1.VirtualMachineInstance, migration *virtv1.VirtualMachineInstanceMigration, sourcePod *k8sv1.Pod) (*k8sv1.Pod, error)
	RenderLaunchManifest(vmi *virtv1.VirtualMachineInstance) (*k8sv1.Pod, error)
	RenderHotplugAttachmentPodTemplate(volumes []*virtv1.Volume, ownerPod *k8sv1.Pod, vmi *virtv1.VirtualMachineInstance, claimMap map[string]*k8sv1.PersistentVolumeClaim) (*k8sv1.Pod, error)
	GetLauncherImage() string
}

type networkAnnotationsGenerator interface {
	GenerateFromActivePod(vmi *virtv1.VirtualMachineInstance, pod *k8sv1.Pod) map[string]string
}

type Controller struct {
	templateService                   templateService
	clientset                         kubecli.KubevirtClient
	Queue                             priorityqueue.PriorityQueue[string]
	vmStore                           cache.Store
	vmiStore                          cache.Store
	podIndexer                        cache.Indexer
	migrationIndexer                  cache.Indexer
	nodeStore                         cache.Store
	pvcStore                          cache.Store
	storageClassStore                 cache.Store
	storageProfileStore               cache.Store
	migrationPolicyStore              cache.Store
	kubevirtStore                     cache.Store
	resourceQuotaIndexer              cache.Indexer
	recorder                          record.EventRecorder
	podExpectations                   *controller.UIDTrackingControllerExpectations
	pvcExpectations                   *controller.UIDTrackingControllerExpectations
	migrationStartLock                *sync.Mutex
	clusterConfig                     *virtconfig.ClusterConfig
	hasSynced                         func() bool
	virtControllerVMIMWorkQueueTracer *traceUtils.Tracer
	netAnnotationsGenerator           networkAnnotationsGenerator

	// the set of cancelled migrations before being handed off to virt-handler.
	// the map keys are migration keys
	handOffLock sync.Mutex
	handOffMap  map[string]struct{}

	unschedulablePendingTimeoutSeconds int64
	catchAllPendingTimeoutSeconds      int64
}

func NewController(templateService templateService,
	vmInformer cache.SharedIndexInformer,
	vmiInformer cache.SharedIndexInformer,
	podInformer cache.SharedIndexInformer,
	migrationInformer cache.SharedIndexInformer,
	nodeInformer cache.SharedIndexInformer,
	pvcInformer cache.SharedIndexInformer,
	storageClassInformer cache.SharedIndexInformer,
	storageProfileInformer cache.SharedIndexInformer,
	migrationPolicyInformer cache.SharedIndexInformer,
	resourceQuotaInformer cache.SharedIndexInformer,
	kubevirtInformer cache.SharedIndexInformer,
	recorder record.EventRecorder,
	clientset kubecli.KubevirtClient,
	clusterConfig *virtconfig.ClusterConfig,
	netAnnotationsGenerator networkAnnotationsGenerator,
) (*Controller, error) {

	c := &Controller{
		templateService: templateService,
		Queue: priorityqueue.New[string]("virt-controller-migration", func(o *priorityqueue.Opts[string]) {
			o.RateLimiter = workqueue.DefaultTypedControllerRateLimiter[string]()
			o.MetricProvider = workqueuemetrics.NewPrometheusMetricsProvider()
		}),
		vmStore:                 vmInformer.GetStore(),
		vmiStore:                vmiInformer.GetStore(),
		podIndexer:              podInformer.GetIndexer(),
		migrationIndexer:        migrationInformer.GetIndexer(),
		nodeStore:               nodeInformer.GetStore(),
		pvcStore:                pvcInformer.GetStore(),
		storageClassStore:       storageClassInformer.GetStore(),
		storageProfileStore:     storageProfileInformer.GetStore(),
		resourceQuotaIndexer:    resourceQuotaInformer.GetIndexer(),
		migrationPolicyStore:    migrationPolicyInformer.GetStore(),
		kubevirtStore:           kubevirtInformer.GetStore(),
		recorder:                recorder,
		clientset:               clientset,
		podExpectations:         controller.NewUIDTrackingControllerExpectations(controller.NewControllerExpectations()),
		pvcExpectations:         controller.NewUIDTrackingControllerExpectations(controller.NewControllerExpectations()),
		migrationStartLock:      &sync.Mutex{},
		clusterConfig:           clusterConfig,
		handOffMap:              make(map[string]struct{}),
		netAnnotationsGenerator: netAnnotationsGenerator,

		unschedulablePendingTimeoutSeconds: defaultUnschedulablePendingTimeoutSeconds,
		catchAllPendingTimeoutSeconds:      defaultCatchAllPendingTimeoutSeconds,
	}

	c.virtControllerVMIMWorkQueueTracer = &traceUtils.Tracer{Threshold: time.Second}
	c.hasSynced = func() bool {
		return vmInformer.HasSynced() &&
			vmiInformer.HasSynced() &&
			podInformer.HasSynced() &&
			migrationInformer.HasSynced() &&
			resourceQuotaInformer.HasSynced() &&
			kubevirtInformer.HasSynced() &&
			storageClassInformer.HasSynced() &&
			storageProfileInformer.HasSynced() &&
			migrationPolicyInformer.HasSynced() &&
			pvcInformer.HasSynced() &&
			nodeInformer.HasSynced()
	}

	_, err := vmiInformer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    c.addVMI,
		DeleteFunc: c.deleteVMI,
		UpdateFunc: c.updateVMI,
	})
	if err != nil {
		return nil, err
	}

	_, err = podInformer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    c.addPod,
		DeleteFunc: c.deletePod,
		UpdateFunc: c.updatePod,
	})
	if err != nil {
		return nil, err
	}

	_, err = migrationInformer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    c.addMigration,
		DeleteFunc: c.deleteMigration,
		UpdateFunc: c.updateMigration,
	})
	if err != nil {
		return nil, err
	}

	_, err = pvcInformer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc: c.addPVC,
	})
	if err != nil {
		return nil, err
	}

	_, err = resourceQuotaInformer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		UpdateFunc: c.updateResourceQuota,
		DeleteFunc: c.deleteResourceQuota,
	})
	if err != nil {
		return nil, err
	}

	_, err = kubevirtInformer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		UpdateFunc: c.updateKubeVirt,
	})
	if err != nil {
		return nil, err
	}

	return c, addVMIPodIndexer(c.podIndexer)
}

func addVMIPodIndexer(podIndexer cache.Indexer) error {
	return podIndexer.AddIndexers(cache.Indexers{
		vmiPodIndex: func(obj any) ([]string, error) {
			pod, ok := obj.(*k8sv1.Pod)
			if !ok {
				return nil, nil
			}
			if pod.Labels == nil {
				return nil, nil
			}
			if value, ok := pod.Labels[virtv1.CreatedByLabel]; ok {
				return []string{value}, nil
			}

			return nil, nil
		},
	})
}

func (c *Controller) Run(threadiness int, stopCh <-chan struct{}) {
	defer controller.HandlePanic()
	defer c.Queue.ShutDown()
	log.Log.Info("Starting migration controller.")

	// Wait for cache sync before we start the pod controller
	cache.WaitForCacheSync(stopCh, c.hasSynced)
	// Start the actual work
	for range threadiness {
		go wait.Until(c.runWorker, time.Second, stopCh)
	}

	<-stopCh
	log.Log.Info("Stopping migration controller.")
}

func (c *Controller) runWorker() {
	for c.Execute() {
	}
}

func (c *Controller) Execute() bool {
	key, priority, quit := c.Queue.GetWithPriority()
	if quit {
		return false
	}

	c.virtControllerVMIMWorkQueueTracer.StartTrace(key, "virt-controller VMIM workqueue", trace.Field{Key: "Workqueue Key", Value: key})
	defer c.virtControllerVMIMWorkQueueTracer.StopTrace(key)
	defer c.Queue.Done(key)

	err := c.execute(key)

	if err != nil {
		log.Log.Reason(err).Infof("reenqueuing Migration %v", key)
		c.Queue.AddWithOpts(priorityqueue.AddOpts{Priority: new(priority), RateLimited: true}, key)
	} else {
		log.Log.V(4).Infof("processed Migration %v", key)
		c.Queue.Forget(key)
	}
	return true
}

// latestApiVersionAndSelectorLabelPatch returns a merge patch setting the latest
// observed API version annotations and, when missing, the migration selector
// label. The annotations have no read-dependency, so on their own they carry
// no precondition. The selector label must not overwrite a live value the
// informer has not observed yet, so when the patch includes it, it also
// carries the cached object's resourceVersion, keeping optimistic concurrency
// for exactly that write: on conflict the controller requeues and retries
// from a fresher cache.
func latestApiVersionAndSelectorLabelPatch(migration *virtv1.VirtualMachineInstanceMigration) ([]byte, error) {
	metadata := map[string]interface{}{
		"annotations": map[string]string{
			virtv1.ControllerAPILatestVersionObservedAnnotation:  virtv1.ApiLatestVersion,
			virtv1.ControllerAPIStorageVersionObservedAnnotation: virtv1.ApiStorageVersion,
		},
	}
	if _, exists := migration.Labels[virtv1.MigrationSelectorLabel]; !exists {
		metadata["labels"] = map[string]string{virtv1.MigrationSelectorLabel: migration.Spec.VMIName}
		metadata["resourceVersion"] = migration.ResourceVersion
	}
	return json.Marshal(map[string]interface{}{"metadata": metadata})
}

func (c *Controller) patchVMI(origVMI, newVMI *virtv1.VirtualMachineInstance) error {
	patchSet := patch.New()
	if !equality.Semantic.DeepEqual(origVMI.Status.MigrationState, newVMI.Status.MigrationState) {
		if origVMI.Status.MigrationState == nil {
			patchSet.AddOption(
				patch.WithTest("/status/migrationState", origVMI.Status.MigrationState),
				patch.WithAdd("/status/migrationState", newVMI.Status.MigrationState))
		} else {
			patchSet.AddOption(
				patch.WithTest("/status/migrationState", origVMI.Status.MigrationState),
				patch.WithReplace("/status/migrationState", newVMI.Status.MigrationState),
			)
		}
	}

	if !equality.Semantic.DeepEqual(origVMI.Labels, newVMI.Labels) {
		patchSet.AddOption(
			patch.WithTest("/metadata/labels", origVMI.Labels),
			patch.WithReplace("/metadata/labels", newVMI.Labels),
		)
	}

	if !patchSet.IsEmpty() {
		patchBytes, err := patchSet.GeneratePayload()
		if err != nil {
			return err
		}
		log.Log.Object(origVMI).V(4).Infof("patch VMI with %s", string(patchBytes))
		if _, err = c.clientset.VirtualMachineInstance(origVMI.Namespace).Patch(context.Background(), origVMI.Name, types.JSONPatchType, patchBytes, v1.PatchOptions{}); err != nil {
			return err
		}
	}
	return nil
}

func (c *Controller) execute(key string) error {
	var vmi *virtv1.VirtualMachineInstance
	var targetPods []*k8sv1.Pod

	// Fetch the latest state from cache
	obj, exists, err := c.migrationIndexer.GetByKey(key)
	if err != nil {
		return err
	}

	if !exists {
		c.podExpectations.DeleteExpectations(key)
		c.removeHandOffKey(key)
		return nil
	}
	migration := obj.(*virtv1.VirtualMachineInstanceMigration)
	logger := log.Log.Object(migration)

	// this must be first step in execution. Writing the object
	// when api version changes ensures our api stored version is updated.
	if !controller.ObservedLatestApiVersionAnnotation(migration) {
		patchBytes, err := latestApiVersionAndSelectorLabelPatch(migration)
		if err != nil {
			return err
		}
		_, err = c.clientset.VirtualMachineInstanceMigration(migration.Namespace).Patch(context.Background(), migration.Name, types.MergePatchType, patchBytes, metav1.PatchOptions{})
		return err
	}

	vmiObj, vmiExists, err := c.vmiStore.GetByKey(fmt.Sprintf("%s/%s", migration.Namespace, migration.Spec.VMIName))
	if err != nil {
		return err
	}

	if !vmiExists {
		if migration.DeletionTimestamp == nil {
			logger.V(3).Infof("Deleting migration for deleted vmi %s/%s", migration.Namespace, migration.Spec.VMIName)
			return c.clientset.VirtualMachineInstanceMigration(migration.Namespace).Delete(context.Background(), migration.Name, v1.DeleteOptions{})
		}
		// nothing to process for a migration that has no VMI
		return nil
	}

	vmi = vmiObj.(*virtv1.VirtualMachineInstance)
	targetPods, err = c.listMatchingTargetPods(migration, vmi)
	if err != nil {
		return err
	}

	needsSync := c.podExpectations.SatisfiedExpectations(key) && c.pvcExpectations.SatisfiedExpectations(key)

	logger.V(4).Infof("processing migration: needsSync %t, hasVMI %t, targetPod len %d", needsSync, vmiExists, len(targetPods))

	var syncErr error

	if needsSync {
		syncErr = c.sync(key, migration, vmi, targetPods)
	}

	err = c.updateStatus(migration, vmi, targetPods, syncErr)
	if err != nil {
		return err
	}

	if syncErr != nil {
		return syncErr
	}

	if migration.IsFinal() {
		err = c.garbageCollectFinalizedMigrations(vmi)
		if err != nil {
			return err
		}
		// re-enqueue of highest priority pending migration since now there is a free spot
		err = c.reEnqueueHighestPriorityPendingMigrations()
		if err != nil {
			return err
		}
	}

	return nil
}

func (c *Controller) reEnqueueHighestPriorityPendingMigrations() error {
	unfinishedMigrations := migrationsutil.ListUnfinishedMigrations(c.migrationIndexer)
	var pendings []*virtv1.VirtualMachineInstanceMigration
	for _, m := range unfinishedMigrations {
		if m.Status.Phase == virtv1.MigrationPending {
			pendings = append(pendings, m)
		}
	}

	sort.Slice(pendings, func(i, j int) bool {
		return *migrationsutil.PriorityFromMigration(pendings[i]) > *migrationsutil.PriorityFromMigration(pendings[j])
	})

	parallelLimit := int(*c.clusterConfig.GetMigrationConfiguration().ParallelMigrationsPerCluster)
	for i := 0; i < min(len(pendings), parallelLimit); i++ {
		key, err := controller.KeyFunc(pendings[i])
		if err != nil {
			continue
		}
		c.Queue.AddWithOpts(priorityqueue.AddOpts{Priority: migrationsutil.PriorityFromMigration(pendings[i])}, key)
	}
	return nil
}

func (c *Controller) canMigrateVMI(migration *virtv1.VirtualMachineInstanceMigration, vmi *virtv1.VirtualMachineInstance) (bool, error) {

	if vmi.Status.MigrationState == nil {
		return true, nil
	} else if vmi.Status.MigrationState.MigrationUID == migration.UID {
		return true, nil
	} else if vmi.Status.MigrationState.MigrationUID == "" {
		return true, nil
	}

	curMigrationUID := vmi.Status.MigrationState.MigrationUID

	// check to see if the curMigrationUID still exists or is finalized
	objs, err := c.migrationIndexer.ByIndex(cache.NamespaceIndex, migration.Namespace)

	if err != nil {
		return false, err
	}
	for _, obj := range objs {
		curMigration := obj.(*virtv1.VirtualMachineInstanceMigration)
		if curMigration.UID != curMigrationUID {
			continue
		}

		if curMigration.IsFinal() {
			// If the other job already completed, it's okay to take over the migration.
			return true, nil
		}
		return false, nil
	}

	return true, nil
}

func (c *Controller) failMigration(migration *virtv1.VirtualMachineInstanceMigration) error {
	if !c.pvcExpectations.SatisfiedExpectations(controller.MigrationKey(migration)) {
		return errors.New("waiting for the migration target PVC to be observed")
	}
	err := backendstorage.MigrationAbort(c.clientset, c.pvcStore, migration)
	if err != nil {
		return err
	}
	migration.Status.Phase = virtv1.MigrationFailed

	return nil
}

func (c *Controller) interruptMigration(migration *virtv1.VirtualMachineInstanceMigration, vmi *virtv1.VirtualMachineInstance) error {
	if vmi == nil || !backendstorage.IsBackendStorageNeeded(vmi) {
		return c.failMigration(migration)
	}

	return backendstorage.RecoverFromBrokenMigration(c.clientset, migration, c.pvcStore, vmi, c.templateService.GetLauncherImage())
}

func (c *Controller) updateStatus(migration *virtv1.VirtualMachineInstanceMigration, vmi *virtv1.VirtualMachineInstance, pods []*k8sv1.Pod, syncError error) error {
	var pod *k8sv1.Pod = nil
	var attachmentPod *k8sv1.Pod = nil
	conditionManager := controller.NewVirtualMachineInstanceMigrationConditionManager()
	migrationCopy := migration.DeepCopy()

	podExists, attachmentPodExists := len(pods) > 0, false
	if podExists {
		pod = pods[0]

		if attachmentPods, err := controller.AttachmentPods(pod, c.podIndexer); err != nil {
			return fmt.Errorf(failedGetAttractionPodsFmt, err)
		} else {
			attachmentPodExists = len(attachmentPods) > 0
			if attachmentPodExists {
				attachmentPod = attachmentPods[0]
			}
		}
	}

	// Status checking of active Migration job.
	//
	// - Fail if any obvious failure is found
	// - Interrupt if something unexpectedly disappeared
	// - Begin progressing migration state based on VMI's MigrationState status.
	if migration.IsFinal() {
		if vmi.IsMigrationSynchronized(migration) && migration.UID == vmi.Status.MigrationState.MigrationUID {
			// Store the finalized migration state data from the VMI status in the migration object
			migrationCopy.Status.MigrationState = vmi.Status.MigrationState
		}

		// Remove the finalizer and conditions if the migration has already completed
		controller.RemoveFinalizer(migrationCopy, virtv1.VirtualMachineInstanceMigrationFinalizer)
	} else if vmi == nil {
		err := c.failMigration(migrationCopy)
		if err != nil {
			return err
		}
		c.recorder.Eventf(migration, k8sv1.EventTypeWarning, controller.FailedMigrationReason, "Migration failed because vmi does not exist.")
		log.Log.Object(migration).Error("vmi does not exist")
	} else if vmi.IsFinal() && !vmi.IsMigrationSource() {
		err := c.interruptMigration(migrationCopy, vmi)
		if err != nil {
			return err
		}
		c.recorder.Eventf(migration, k8sv1.EventTypeWarning, controller.FailedMigrationReason, "Migration failed vmi shutdown during migration.")
		log.Log.Object(migration).Error("Unable to migrate vmi because vmi is shutdown.")
	} else if migration.DeletionTimestamp != nil && !c.isMigrationHandedOff(migration, vmi) {
		if !conditionManager.HasCondition(migration, virtv1.VirtualMachineInstanceMigrationAbortRequested) {
			condition := virtv1.VirtualMachineInstanceMigrationCondition{
				Type:          virtv1.VirtualMachineInstanceMigrationAbortRequested,
				Status:        k8sv1.ConditionTrue,
				LastProbeTime: v1.Now(),
			}
			migrationCopy.Status.Conditions = append(migrationCopy.Status.Conditions, condition)
		}
		err := c.failMigration(migrationCopy)
		if err != nil {
			return err
		}
		c.recorder.Eventf(migration, k8sv1.EventTypeWarning, controller.FailedMigrationReason, "Migration failed due to being canceled")
	} else if podExists && controller.PodIsDown(pod) {
		err := c.interruptMigration(migrationCopy, vmi)
		if err != nil {
			return err
		}
		c.recorder.Eventf(migration, k8sv1.EventTypeWarning, controller.FailedMigrationReason, "Migration failed because target pod shutdown during migration")
		log.Log.Object(migration).Errorf("target pod %s/%s shutdown during migration", pod.Namespace, pod.Name)
		if err := c.handlePostHandoffMigrationCancel(migration, vmi); err != nil {
			return err
		}
	} else if migration.TargetIsCreated() && !podExists && migration.IsLocalOrDecentralizedTarget() {
		err := c.interruptMigration(migrationCopy, vmi)
		if err != nil {
			return err
		}
		c.recorder.Eventf(migration, k8sv1.EventTypeWarning, controller.FailedMigrationReason, "Migration target pod was removed during active migration.")
		log.Log.Object(migration).Error("target pod disappeared during migration")
	} else if migration.TargetIsHandedOff() && !vmi.IsMigrationSynchronized(migration) {
		err := c.failMigration(migrationCopy)
		if err != nil {
			return err
		}
		c.recorder.Eventf(migration, k8sv1.EventTypeWarning, controller.FailedMigrationReason, "VMI's migration state was cleared during the active migration.")
		log.Log.Object(migration).Error("vmi migration state cleared during migration")
	} else if migration.TargetIsHandedOff() &&
		vmi.IsMigrationSynchronized(migration) &&
		vmi.Status.MigrationState.MigrationUID != migration.UID {
		err := c.failMigration(migrationCopy)
		if err != nil {
			return err
		}
		c.recorder.Eventf(migration, k8sv1.EventTypeWarning, controller.FailedMigrationReason, "VMI's migration state was taken over by another migration job during active migration.")
		log.Log.Object(migration).Error("vmi's migration state was taken over by another migration object")
	} else if vmi.IsMigrationSynchronized(migration) &&
		vmi.Status.MigrationState.MigrationUID == migration.UID &&
		vmi.Status.MigrationState.Failed {
		err := c.failMigration(migrationCopy)
		if err != nil {
			return err
		}
		c.recorder.Eventf(migration, k8sv1.EventTypeWarning, controller.FailedMigrationReason, "source node reported migration failed")
		log.Log.Object(migration).Errorf("VMI %s/%s reported migration failed", vmi.Namespace, vmi.Name)

	} else if migration.DeletionTimestamp != nil && !migration.IsFinal() &&
		!conditionManager.HasCondition(migration, virtv1.VirtualMachineInstanceMigrationAbortRequested) {
		condition := virtv1.VirtualMachineInstanceMigrationCondition{
			Type:          virtv1.VirtualMachineInstanceMigrationAbortRequested,
			Status:        k8sv1.ConditionTrue,
			LastProbeTime: v1.Now(),
		}
		migrationCopy.Status.Conditions = append(migrationCopy.Status.Conditions, condition)
	} else if attachmentPodExists && controller.PodIsDown(attachmentPod) {
		err := c.failMigration(migrationCopy)
		if err != nil {
			return err
		}
		c.recorder.Eventf(migration, k8sv1.EventTypeWarning, controller.FailedMigrationReason, "Migration failed because target attachment pod shutdown during migration")
		log.Log.Object(migration).Errorf("target attachment pod %s/%s shutdown during migration", attachmentPod.Namespace, attachmentPod.Name)
	} else if errors.Is(syncError, services.ErrCPUsFromDRANotMigratable) {
		err := c.failMigration(migrationCopy)
		if err != nil {
			return err
		}
		c.recorder.Eventf(migration, k8sv1.EventTypeWarning, controller.FailedMigrationReason, "Migration failed because %v", services.ErrCPUsFromDRANotMigratable)
		log.Log.Object(migration).Reason(syncError).Error("Migration failed because the VMI's CPUs are provisioned through DRA")
	} else {
		err := c.processMigrationPhase(migration, migrationCopy, pod, attachmentPod, vmi, syncError)
		if err != nil {
			return err
		}
	}

	updateDecentralizedMigrationCondition(vmi, migrationCopy, conditionManager)

	controller.SetVMIMigrationPhaseTransitionTimestamp(migration, migrationCopy)
	controller.SetSourcePod(migrationCopy, vmi, c.podIndexer)
	if err := c.setSynchronizationAddressStatus(migrationCopy); err != nil {
		return err
	}

	if !equality.Semantic.DeepEqual(migration.Status, migrationCopy.Status) {
		var err error
		migration, err = c.clientset.VirtualMachineInstanceMigration(migrationCopy.Namespace).UpdateStatus(context.Background(), migrationCopy, v1.UpdateOptions{})
		if err != nil {
			return err
		}
	}
	if !equality.Semantic.DeepEqual(migration.Finalizers, migrationCopy.Finalizers) {
		_, err := c.clientset.VirtualMachineInstanceMigration(migrationCopy.Namespace).Update(context.Background(), migrationCopy, metav1.UpdateOptions{})
		if err != nil {
			return err
		}
	}
	return nil
}

func updateDecentralizedMigrationCondition(vmi *virtv1.VirtualMachineInstance, migrationCopy *virtv1.VirtualMachineInstanceMigration, conditionManager *controller.VirtualMachineInstanceMigrationConditionManager) error {
	if vmiCondition := controller.NewVirtualMachineInstanceConditionManager().GetCondition(vmi, virtv1.VirtualMachineInstanceDecentralizedLiveMigrationFailure); vmiCondition != nil {
		condition := virtv1.VirtualMachineInstanceMigrationCondition{
			Type:          virtv1.VirtualMachineInstanceDecentralizedMigrationBlocked,
			Reason:        vmiCondition.Reason,
			Message:       vmiCondition.Message,
			Status:        k8sv1.ConditionTrue,
			LastProbeTime: v1.Now(),
		}
		if !conditionManager.HasCondition(migrationCopy, virtv1.VirtualMachineInstanceDecentralizedMigrationBlocked) {
			migrationCopy.Status.Conditions = append(migrationCopy.Status.Conditions, condition)
		} else {
			conditionManager.UpdateCondition(migrationCopy, &condition)
		}
	} else {
		conditionManager.RemoveCondition(migrationCopy, virtv1.VirtualMachineInstanceDecentralizedMigrationBlocked)
	}
	return nil
}

func (c *Controller) setSynchronizationAddressStatus(migration *virtv1.VirtualMachineInstanceMigration) error {
	kvs := c.kubevirtStore.List()
	if len(kvs) > 1 {
		log.Log.Errorf("More than one KubeVirt custom resource detected: %v", len(kvs))
		return fmt.Errorf("more than one KubeVirt custom resource detected: %v", len(kvs))
	}

	if len(kvs) == 1 {
		kv, ok := kvs[0].(*virtv1.KubeVirt)
		if !ok {
			log.Log.Errorf("found unknown object in kubevirt store %v", kvs[0])
			return fmt.Errorf("found unknown object in kubevirt store %v", kvs[0])
		}
		migration.Status.SynchronizationAddresses = kv.Status.SynchronizationAddresses
	}
	return nil
}

func (c *Controller) processMigrationPhase(
	migration, migrationCopy *virtv1.VirtualMachineInstanceMigration,
	pod, attachmentPod *k8sv1.Pod,
	vmi *virtv1.VirtualMachineInstance,
	syncError error,
) error {
	conditionManager := controller.NewVirtualMachineInstanceMigrationConditionManager()
	vmiConditionManager := controller.NewVirtualMachineInstanceConditionManager()
	switch migration.Status.Phase {
	case virtv1.MigrationPhaseUnset:
		canMigrate, err := c.canMigrateVMI(migration, vmi)
		if err != nil {
			return err
		}

		if canMigrate {
			if migration.IsDecentralizedTarget() {
				migrationCopy.Status.Phase = virtv1.MigrationWaitingForSync
			} else if migration.IsDecentralizedSource() {
				migrationCopy.Status.Phase = virtv1.MigrationSynchronizing
			} else {
				migrationCopy.Status.Phase = virtv1.MigrationPending
			}
		} else {
			// can not migrate because there is an active migration already
			// in progress for this VMI.
			err := c.failMigration(migrationCopy)
			if err != nil {
				return err
			}
			c.recorder.Eventf(migration, k8sv1.EventTypeWarning, controller.FailedMigrationReason, "VMI is not eligible for migration because another migration job is in progress.")
			log.Log.Object(migration).Error("Migration object ont eligible for migration because another job is in progress")
		}
	case virtv1.MigrationPending:
		if hasOngoingBackup, err := c.handleVMBackup(migrationCopy, vmi); hasOngoingBackup || err != nil {
			return err
		}

		if hasUtilityVolumes, err := c.handleUtilityVolumes(migrationCopy, vmi); err != nil || hasUtilityVolumes {
			return err
		}
		if migration.IsLocalOrDecentralizedTarget() {
			if pod != nil {
				if controller.VMIHasHotplugVolumes(vmi) {
					if attachmentPod != nil && controller.IsPodReady(attachmentPod) {
						migrationCopy.Status.Phase = virtv1.MigrationScheduling
					}
				} else {
					migrationCopy.Status.Phase = virtv1.MigrationScheduling
				}
			} else if syncError != nil && strings.Contains(syncError.Error(), "exceeded quota") && !conditionManager.HasCondition(migration, virtv1.VirtualMachineInstanceMigrationRejectedByResourceQuota) {
				condition := virtv1.VirtualMachineInstanceMigrationCondition{
					Type:          virtv1.VirtualMachineInstanceMigrationRejectedByResourceQuota,
					Status:        k8sv1.ConditionTrue,
					LastProbeTime: v1.Now(),
				}
				migrationCopy.Status.Conditions = append(migrationCopy.Status.Conditions, condition)
			}
		} else {
			if migration.IsDecentralizedSource() && vmi.IsRunning() {
				// Decentralized source migration, switch to scheduling.
				migrationCopy.Status.Phase = virtv1.MigrationScheduling
			}
		}
	case virtv1.MigrationWaitingForSync:
		if vmi.IsMigrationSourceSynchronized() {
			migrationCopy.Status.Phase = virtv1.MigrationPending
		}
	case virtv1.MigrationSynchronizing:
		if vmi.IsMigrationSynchronized(migration) {
			// Sync happened, switch to MigrationPendingTargetVMI
			migrationCopy.Status.Phase = virtv1.MigrationPending
		}
	case virtv1.MigrationScheduling:
		conditionManager.RemoveCondition(migrationCopy, virtv1.VirtualMachineInstanceMigrationRejectedByResourceQuota)
		if migration.IsDecentralizedSource() {
			if err := c.patchMigratedVolumesForDecentralizedMigration(vmi); err != nil {
				return err
			}
			if vmi.Status.MigrationState.TargetState.Pod != "" {
				migrationCopy.Status.Phase = virtv1.MigrationScheduled
			}
		} else if pod != nil && controller.IsPodReady(pod) {
			if controller.VMIHasHotplugVolumes(vmi) {
				if attachmentPod != nil && controller.IsPodReady(attachmentPod) {
					log.Log.Object(migration).V(5).Infof("attachment pod %s for vmi %s/%s is ready", attachmentPod.Name, vmi.Namespace, vmi.Name)
					migrationCopy.Status.Phase = virtv1.MigrationScheduled
				}
			} else {
				migrationCopy.Status.Phase = virtv1.MigrationScheduled
			}
		}
	case virtv1.MigrationScheduled:
		if vmi.IsTargetPreparing(migration) {
			migrationCopy.Status.Phase = virtv1.MigrationPreparingTarget
		}
	case virtv1.MigrationPreparingTarget:
		if (migration.IsLocalOrDecentralizedSource() && vmi.IsMigrationSourceSynchronized() && vmi.Status.MigrationState.TargetState.NodeAddress != nil) ||
			(migration.IsLocalOrDecentralizedTarget() && vmi.Status.MigrationState.TargetNode != "" && vmi.Status.MigrationState.TargetNodeAddress != "") {
			migrationCopy.Status.Phase = virtv1.MigrationTargetReady
		}
	case virtv1.MigrationTargetReady:
		if vmi.Status.MigrationState.StartTimestamp != nil {
			migrationCopy.Status.Phase = virtv1.MigrationRunning
		}
	case virtv1.MigrationRunning:
		if migration.IsLocalOrDecentralizedTarget() {
			_, exists := pod.Annotations[virtv1.MigrationTargetReadyTimestamp]
			if !exists && vmi.Status.MigrationState.TargetNodeDomainReadyTimestamp != nil {
				if backendstorage.IsBackendStorageNeeded(vmi) {
					err := backendstorage.MigrationHandoff(c.clientset, c.pvcStore, migration, vmi)
					if err != nil {
						return err
					}
				}

				patchBytes, err := patch.New(
					patch.WithAdd(fmt.Sprintf("/metadata/annotations/%s", patch.EscapeJSONPointer(virtv1.MigrationTargetReadyTimestamp)), vmi.Status.MigrationState.TargetNodeDomainReadyTimestamp.String()),
				).GeneratePayload()
				if err != nil {
					return err
				}

				if _, err = c.clientset.CoreV1().Pods(pod.Namespace).Patch(context.Background(), pod.Name, types.JSONPatchType, patchBytes, v1.PatchOptions{}); err != nil {
					return err
				}
			}
		}
		log.Log.Object(vmi).V(4).Infof("is migration completed: %t, uid %s", vmi.IsMigrationCompleted(), vmi.UID)
		if vmi.Status.MigrationState.Completed &&
			!vmiConditionManager.HasCondition(vmi, virtv1.VirtualMachineInstanceVCPUChange) &&
			!vmiConditionManager.HasConditionWithStatus(vmi, virtv1.VirtualMachineInstanceMemoryChange, k8sv1.ConditionTrue) &&
			!vmiConditionManager.HasConditionWithStatus(vmi, virtv1.VirtualMachineInstanceMigrationRequired, k8sv1.ConditionTrue) {
			stateReady, err := c.vmStateVolumeReady(migration, vmi)
			if err != nil {
				return err
			}
			if !stateReady {
				// The VM controller mirrors the VMI status asynchronously.
				c.Queue.AddWithOpts(priorityqueue.AddOpts{Priority: new(migrationsutil.QueuePriorityRunning), After: time.Second}, controller.MigrationKey(migration))
				return nil
			}
			migrationCopy.Status.Phase = virtv1.MigrationSucceeded
			c.recorder.Eventf(migration, k8sv1.EventTypeNormal, controller.SuccessfulMigrationReason, "Source node reported migration succeeded")
		}
	}
	return nil
}

func (c *Controller) vmStateVolumeReady(migration *virtv1.VirtualMachineInstanceMigration, vmi *virtv1.VirtualMachineInstance) (bool, error) {
	state := migration.Status.MigrationState
	if migration.IsDecentralized() || state == nil || state.TargetPersistentStatePVCName == "" ||
		state.TargetPersistentStatePVCName == state.SourcePersistentStatePVCName {
		return true, nil
	}

	owner := metav1.GetControllerOf(vmi)
	if owner == nil || owner.Kind != virtv1.VirtualMachineGroupVersionKind.Kind {
		return true, nil
	}
	obj, exists, err := c.vmStore.GetByKey(controller.NamespacedKey(vmi.Namespace, owner.Name))
	if err != nil {
		return false, err
	}
	if !exists {
		return false, nil
	}
	vm := obj.(*virtv1.VirtualMachine)
	if vm.UID != owner.UID {
		return false, nil
	}
	if vm.DeletionTimestamp != nil {
		return true, nil
	}
	volume := vm.Status.VirtualMachineStateVolume
	return volume != nil && volume.PersistentVolumeClaimInfo != nil &&
		volume.PersistentVolumeClaimInfo.ClaimName == state.TargetPersistentStatePVCName, nil
}

func setTargetPodSELinuxLevel(pod *k8sv1.Pod, vmiSeContext string) error {
	// The target pod may share resources with the sources pod (RWX disks for example)
	// Therefore, it needs to share the same SELinux categories to inherit the same permissions
	// Note: there is a small probablility that the target pod will share the same categories as another pod on its node.
	//   It is a slight security concern, but not as bad as removing categories on all shared objects for the duration of the migration.
	if vmiSeContext == "none" {
		// The SelinuxContext is explicitly set to "none" when SELinux is not present
		return nil
	}
	if vmiSeContext == "" {
		return fmt.Errorf("SELinux context not set on VMI status")
	} else {
		seContext, err := selinux.NewContext(vmiSeContext)
		if err != nil {
			return err
		}
		level, exists := seContext["level"]
		if exists && level != "" {
			// The SELinux context looks like "system_u:object_r:container_file_t:s0:c1,c2", we care about "s0:c1,c2"
			if pod.Spec.SecurityContext == nil {
				pod.Spec.SecurityContext = &k8sv1.PodSecurityContext{}
			}
			pod.Spec.SecurityContext.SELinuxOptions = &k8sv1.SELinuxOptions{
				Level: level,
			}
		}
	}

	return nil
}

func createMigrationPodAntiAffinityRule(templatePod *k8sv1.Pod, vmi *virtv1.VirtualMachineInstance) {
	antiAffinityTerm := k8sv1.PodAffinityTerm{
		LabelSelector: &v1.LabelSelector{
			MatchLabels: map[string]string{
				virtv1.CreatedByLabel: string(vmi.UID),
			},
		},
		TopologyKey: k8sv1.LabelHostname,
	}
	antiAffinityRule := &k8sv1.PodAntiAffinity{
		RequiredDuringSchedulingIgnoredDuringExecution: []k8sv1.PodAffinityTerm{antiAffinityTerm},
	}

	if templatePod.Spec.Affinity == nil {
		templatePod.Spec.Affinity = &k8sv1.Affinity{
			PodAntiAffinity: antiAffinityRule,
		}
	} else if templatePod.Spec.Affinity.PodAntiAffinity == nil {
		templatePod.Spec.Affinity.PodAntiAffinity = antiAffinityRule
	} else {
		templatePod.Spec.Affinity.PodAntiAffinity.RequiredDuringSchedulingIgnoredDuringExecution = append(templatePod.Spec.Affinity.PodAntiAffinity.RequiredDuringSchedulingIgnoredDuringExecution, antiAffinityTerm)
	}
}

func createDecentralizedMigrationPodAntiAffinity(templatePod *k8sv1.Pod, vmi *virtv1.VirtualMachineInstance) {
	// Node anti affinity set create anti affinity rules
	// for the migration target pod
	if templatePod.Spec.Affinity == nil {
		templatePod.Spec.Affinity = &k8sv1.Affinity{}
	}
	if templatePod.Spec.Affinity.NodeAffinity == nil {
		templatePod.Spec.Affinity.NodeAffinity = &k8sv1.NodeAffinity{}
	}
	if templatePod.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution == nil {
		templatePod.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution = &k8sv1.NodeSelector{}
	}
	if templatePod.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms == nil {
		templatePod.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms = []k8sv1.NodeSelectorTerm{}
		templatePod.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms = append(templatePod.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms, k8sv1.NodeSelectorTerm{})
	}
	templatePod.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms[0].MatchExpressions = append(templatePod.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms[0].MatchExpressions,
		k8sv1.NodeSelectorRequirement{
			Key:      k8sv1.LabelHostname,
			Operator: k8sv1.NodeSelectorOpNotIn,
			Values:   []string{vmi.Status.MigrationState.SourceState.Node},
		},
	)
}

// addRequiredNodeAffinityTerm ANDs req onto pod's required node affinity.
func addRequiredNodeAffinityTerm(pod *k8sv1.Pod, req k8sv1.NodeSelectorRequirement) {
	if pod.Spec.Affinity == nil {
		pod.Spec.Affinity = &k8sv1.Affinity{}
	}
	if pod.Spec.Affinity.NodeAffinity == nil {
		pod.Spec.Affinity.NodeAffinity = &k8sv1.NodeAffinity{}
	}
	nodeAffinity := pod.Spec.Affinity.NodeAffinity
	if nodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution == nil {
		nodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution = &k8sv1.NodeSelector{}
	}
	nodeSelector := nodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution
	if len(nodeSelector.NodeSelectorTerms) == 0 {
		nodeSelector.NodeSelectorTerms = []k8sv1.NodeSelectorTerm{{}}
	}
	// NodeSelectorTerms are ORed, so req must be ANDed onto every term.
	for i := range nodeSelector.NodeSelectorTerms {
		nodeSelector.NodeSelectorTerms[i].MatchExpressions = append(nodeSelector.NodeSelectorTerms[i].MatchExpressions, req)
	}
}

// desiredVirtHandlerImageHash returns the fingerprint of the virt-handler
// image the KubeVirt CR is currently rolling out to, or "" if unknown.
//
// Uses TargetDeploymentConfig, not ObservedDeploymentConfig: the latter
// only updates once the rollout fully completes, which would make this a
// no-op for the whole upgrade window it needs to cover.
func (c *Controller) desiredVirtHandlerImageHash() (string, error) {
	kv := c.clusterConfig.GetConfigFromKubeVirtCR()
	if kv == nil || kv.Status.TargetDeploymentConfig == "" {
		return "", nil
	}
	var deploymentConfig operatorutil.KubeVirtDeploymentConfig
	if err := json.Unmarshal([]byte(kv.Status.TargetDeploymentConfig), &deploymentConfig); err != nil {
		return "", fmt.Errorf("failed to unmarshal target deployment config: %v", err)
	}
	return util.ImageHashLabelValue(deploymentConfig.GetHandlerImage()), nil
}

func (c *Controller) createTargetPod(migration *virtv1.VirtualMachineInstanceMigration, vmi *virtv1.VirtualMachineInstance, sourcePod *k8sv1.Pod) error {
	if !c.pvcExpectations.SatisfiedExpectations(controller.MigrationKey(migration)) {
		// Give time to the PVC informer to update itself
		return nil
	}
	selinuxContext := vmi.Status.SelinuxContext

	templatePod, err := c.templateService.RenderMigrationManifest(vmi, migration, sourcePod)
	if err != nil {
		return fmt.Errorf("failed to render launch manifest: %w", err)
	}

	if migration.IsDecentralizedTarget() {
		createDecentralizedMigrationPodAntiAffinity(templatePod, vmi)
		selinuxContext = vmi.Status.MigrationState.SourceState.SelinuxContext
	} else {
		createMigrationPodAntiAffinityRule(templatePod, vmi)
	}

	nodeSelector := make(map[string]string)
	maps.Copy(nodeSelector, migration.Spec.AddedNodeSelector)
	maps.Copy(nodeSelector, templatePod.Spec.NodeSelector)
	templatePod.Spec.NodeSelector = nodeSelector

	templatePod.ObjectMeta.Labels[virtv1.MigrationJobLabel] = string(migration.UID)
	templatePod.ObjectMeta.Annotations[virtv1.MigrationJobNameAnnotation] = migration.Name

	// If cpu model is "host model" allow migration only to nodes that supports this cpu model
	if cpu := vmi.Spec.Domain.CPU; cpu != nil && cpu.Model == virtv1.CPUModeHostModel {
		var nodeSelectors map[string]string

		if migration.IsDecentralizedTarget() {
			nodeSelectors, err = getNodeSelectorsFromVMIMigrationSourceState(vmi.Status.MigrationState.SourceState)
		} else {
			node, err := c.getNodeForVMI(vmi)
			if err != nil {
				return err
			}
			nodeSelectors, err = prepareNodeSelectorForHostCpuModel(node, templatePod, sourcePod.Spec.NodeSelector)
		}
		if err != nil {
			return err
		}
		maps.Copy(templatePod.Spec.NodeSelector, nodeSelectors)
	}

	// Ensure migration happens only between nodes with the same CPU vendor
	// This prevents migrations between AMD and Intel nodes which are not supported
	vendorLabelKey := getCPUVendorLabelKey(templatePod.Spec.NodeSelector)
	if vendorLabelKey == "" {
		var sourceLabels map[string]string
		if migration.IsDecentralizedTarget() {
			sourceLabels = vmi.Status.MigrationState.SourceState.NodeSelectors
		} else {
			node, err := c.getNodeForVMI(vmi)
			if err != nil {
				return err
			}
			sourceLabels = node.Labels
		}

		vendorLabelKey = getCPUVendorLabelKey(sourceLabels)
		if vendorLabelKey != "" {
			templatePod.Spec.NodeSelector[vendorLabelKey] = "true"
		}
	}

	// Don't migrate off a node running the desired virt-handler image onto
	// one that isn't: virt-handlers on either side of a rollout may follow
	// different migration rules. The reverse direction stays unrestricted.
	if !migration.IsDecentralizedTarget() {
		desiredHandlerHash, err := c.desiredVirtHandlerImageHash()
		if err != nil {
			return err
		}
		if desiredHandlerHash != "" {
			sourceNode, err := c.getNodeForVMI(vmi)
			if err != nil {
				return err
			}
			if sourceNode.Labels[virtv1.VirtHandlerImageHashLabel] == desiredHandlerHash {
				addRequiredNodeAffinityTerm(templatePod, k8sv1.NodeSelectorRequirement{
					Key:      virtv1.VirtHandlerImageHashLabel,
					Operator: k8sv1.NodeSelectorOpIn,
					Values:   []string{desiredHandlerHash},
				})
			}
		}
	}

	matchLevelOnTarget := c.clusterConfig.GetMigrationConfiguration().MatchSELinuxLevelOnMigration
	if matchLevelOnTarget == nil || *matchLevelOnTarget {
		err = setTargetPodSELinuxLevel(templatePod, selinuxContext)
		if err != nil {
			return err
		}
	}

	// This is used by the functional test to simulate failures
	computeImageOverride, ok := migration.Annotations[virtv1.FuncTestMigrationTargetImageOverrideAnnotation]
	if ok && computeImageOverride != "" {
		for i, container := range templatePod.Spec.Containers {
			if container.Name == "compute" {
				container.Image = computeImageOverride
				templatePod.Spec.Containers[i] = container
				break
			}
		}
	}

	key := controller.MigrationKey(migration)
	c.podExpectations.ExpectCreations(key, 1)
	pod, err := c.clientset.CoreV1().Pods(vmi.GetNamespace()).Create(context.Background(), templatePod, v1.CreateOptions{})
	if err != nil {
		if k8serrors.IsForbidden(err) && strings.Contains(err.Error(), "violates PodSecurity") {
			err = fmt.Errorf("failed to create target pod for vmi %s/%s, it needs a privileged namespace to run: %w", vmi.GetNamespace(), vmi.GetName(), err)
			c.recorder.Eventf(vmi, k8sv1.EventTypeWarning, controller.FailedCreatePodReason, services.FailedToRenderLaunchManifestErrFormat, err)

		} else {
			c.recorder.Eventf(vmi, k8sv1.EventTypeWarning, controller.FailedCreatePodReason, "Error creating pod: %v", err)
			err = fmt.Errorf("failed to create vmi migration target pod: %v", err)
		}
		c.podExpectations.CreationObserved(key)
		return err
	}
	log.Log.Object(vmi).V(5).Infof("Created migration target pod %s/%s with uuid %s for migration %s with uuid %s", pod.Namespace, pod.Name, string(pod.UID), migration.Name, string(migration.UID))
	c.recorder.Eventf(migration, k8sv1.EventTypeNormal, controller.SuccessfulCreatePodReason, "Created migration target pod %s", pod.Name)
	return nil
}

// handleMigrationBackoff introduce a backoff (when needed) only for migrations
// created by the evacuation controller.
func (c *Controller) handleMigrationBackoff(key string, vmi *virtv1.VirtualMachineInstance, migration *virtv1.VirtualMachineInstanceMigration) error {
	if _, exists := migration.Annotations[virtv1.FuncTestForceIgnoreMigrationBackoffAnnotation]; exists {
		return nil
	}
	_, existsEvacMig := migration.Annotations[virtv1.EvacuationMigrationAnnotation]
	_, existsWorkUpdMig := migration.Annotations[virtv1.WorkloadUpdateMigrationAnnotation]
	if !existsEvacMig && !existsWorkUpdMig {
		return nil
	}

	migrations, err := c.listBackoffEligibleMigrations(vmi.Namespace, vmi.Name)
	if err != nil {
		return err
	}
	if len(migrations) < 2 {
		return nil
	}

	// Newest first
	sort.Sort(sort.Reverse(vmimCollection(migrations)))
	if migrations[0].UID != migration.UID {
		return nil
	}

	backoff := time.Second * 0
	for _, m := range migrations[1:] {
		if m.Status.Phase == virtv1.MigrationSucceeded {
			break
		}
		if m.DeletionTimestamp != nil {
			continue
		}

		if m.Status.Phase == virtv1.MigrationFailed {
			if backoff == 0 {
				backoff = time.Second * 20
			} else {
				backoff = backoff * 2
			}
		}
	}
	if backoff == 0 {
		return nil
	}

	getFailedTS := func(migration *virtv1.VirtualMachineInstanceMigration) metav1.Time {
		for _, ts := range migration.Status.PhaseTransitionTimestamps {
			if ts.Phase == virtv1.MigrationFailed {
				return ts.PhaseTransitionTimestamp
			}
		}
		return metav1.Time{}
	}

	outOffBackoffTS := getFailedTS(migrations[1]).Add(backoff)
	backoff = outOffBackoffTS.Sub(time.Now())

	if backoff > 0 {
		log.Log.Object(vmi).Errorf("vmi in migration backoff, re-enqueueing after %v", backoff)
		c.Queue.AddWithOpts(priorityqueue.AddOpts{Priority: new(migrationsutil.QueuePriorityRunning), After: backoff}, key)
		return migrationBackoffError
	}
	return nil
}

func (c *Controller) handleMarkMigrationFailedOnVMI(migration *virtv1.VirtualMachineInstanceMigration, vmi *virtv1.VirtualMachineInstance) error {
	now := v1.Now()

	// Use field-level "add" patches instead of whole-object test+replace.
	// The RFC 6902 "add" operation creates the member when absent (omitempty
	// fields like "failed" and "completed" are absent when false) and
	// replaces it when present, making the patch idempotent and free from
	// conflicts with concurrent sync-controller field-level patches.
	// A test on migrationUid ensures the patch is rejected if a new
	// migration has replaced the MigrationState since we read it.
	patchSet := patch.New(
		patch.WithTest("/status/migrationState/migrationUid", string(migration.UID)),
		patch.WithAdd("/status/migrationState/failed", true),
		patch.WithAdd("/status/migrationState/completed", true),
	)
	if vmi.Status.MigrationState.EndTimestamp == nil {
		patchSet.AddOption(patch.WithAdd("/status/migrationState/endTimestamp", now))
	}
	if vmi.Status.MigrationState.StartTimestamp == nil {
		patchSet.AddOption(patch.WithAdd("/status/migrationState/startTimestamp", now))
	}
	if vmi.Status.MigrationState.FailureReason == "" {
		failureReason := "Target pod is down"
		patchSet.AddOption(patch.WithAdd("/status/migrationState/failureReason", failureReason))
	}

	patchBytes, err := patchSet.GeneratePayload()
	if err != nil {
		return err
	}
	log.Log.Object(vmi).V(4).Infof("patch VMI with %s", string(patchBytes))
	if _, err = c.clientset.VirtualMachineInstance(vmi.Namespace).Patch(context.Background(), vmi.Name, types.JSONPatchType, patchBytes, v1.PatchOptions{}); err != nil {
		log.Log.Reason(err).Object(vmi).Errorf("Failed to patch VMI status to indicate migration %s/%s failed.", migration.Namespace, migration.Name)
		return err
	}

	log.Log.Object(vmi).Infof("Marked Migration %s/%s failed on vmi due to target pod disappearing before migration kicked off.", migration.Namespace, migration.Name)
	c.recorder.Event(vmi, k8sv1.EventTypeWarning, controller.FailedMigrationReason, fmt.Sprintf("VirtualMachineInstance migration uid %s failed. reason: Target pod is down", string(migration.UID)))

	return nil
}

func (c *Controller) handlePreHandoffMigrationCancel(migration *virtv1.VirtualMachineInstanceMigration, vmi *virtv1.VirtualMachineInstance, pod *k8sv1.Pod) error {
	if pod == nil {
		return nil
	}

	c.podExpectations.ExpectDeletions(controller.MigrationKey(migration), []string{controller.PodKey(pod)})
	err := c.clientset.CoreV1().Pods(pod.Namespace).Delete(context.Background(), pod.Name, v1.DeleteOptions{})
	if err != nil {
		c.podExpectations.DeletionObserved(controller.MigrationKey(migration), controller.PodKey(pod))
		c.recorder.Eventf(migration, k8sv1.EventTypeWarning, controller.FailedDeletePodReason, "Error deleting canceled migration target pod: %v", err)
		return fmt.Errorf("cannot delete pending target pod %s/%s for migration although migration is aborted", pod.Name, pod.Namespace)
	}

	reason := fmt.Sprintf("migration canceled and pod %s/%s is deleted", pod.Namespace, pod.Name)
	log.Log.Object(vmi).Infof("Deleted pending migration target pod with uuid %s for migration %s with uuid %s with reason [%s]", string(pod.UID), migration.Name, string(migration.UID), reason)
	c.recorder.Event(migration, k8sv1.EventTypeNormal, controller.SuccessfulDeletePodReason, reason)
	return nil
}

func (c *Controller) getNodeSelectorsFromNodeName(nodeName string) (map[string]string, error) {
	obj, exists, err := c.nodeStore.GetByKey(nodeName)
	if err != nil {
		return nil, err
	}
	res := make(map[string]string)
	if exists {
		node := obj.(*k8sv1.Node)
		for key, value := range node.Labels {
			if strings.HasPrefix(key, virtv1.HostModelCPULabel) || strings.HasPrefix(key, virtv1.HostModelRequiredFeaturesLabel) || strings.HasPrefix(key, virtv1.CPUModelVendorLabel) {
				res[key] = value
			}
		}
	}
	return res, nil
}

// updateTargetPodNetworkInfo generates the network-info annotation from the target pod's network-status
func (c *Controller) updateTargetPodNetworkInfo(vmi *virtv1.VirtualMachineInstance, pod *k8sv1.Pod) error {
	newAnnotations := c.netAnnotationsGenerator.GenerateFromActivePod(vmi, pod)
	_, err := controller.SyncPodAnnotations(c.clientset, pod, newAnnotations)
	return err
}

func (c *Controller) handleTargetPodHandoff(migration *virtv1.VirtualMachineInstanceMigration, vmi *virtv1.VirtualMachineInstance, pod *k8sv1.Pod) error {

	if vmi.IsMigrationSynchronized(migration) && vmi.Status.MigrationState != nil && vmi.Status.MigrationState.MigrationUID == migration.UID {
		// already handed off
		return nil
	}

	vmiCopy := vmi.DeepCopy()
	if vmiCopy.Status.MigrationState == nil || !migration.IsDecentralized() {
		vmiCopy.Status.MigrationState = &virtv1.VirtualMachineInstanceMigrationState{}
	} else {
		vmiCopy.Status.MigrationState.Completed = false
		vmiCopy.Status.MigrationState.Failed = false
	}
	vmiCopy.Status.MigrationState.MigrationUID = migration.UID
	vmiCopy.Status.MigrationState.TargetNode = pod.Spec.NodeName
	vmiCopy.Status.MigrationState.SourceNode = vmi.Status.NodeName
	vmiCopy.Status.MigrationState.TargetPod = pod.Name

	// Set target memory overhead from pod annotation
	if c.clusterConfig.VmiMemoryOverheadReportEnabled() {
		c.updateTargetMemoryOverheadFromPod(vmiCopy, pod)
	}

	if migration.IsDecentralized() {
		vmiCopy.Status.MigrationState.TargetState.MigrationUID = migration.UID
		vmiCopy.Status.MigrationState.TargetState.Node = pod.Spec.NodeName
		vmiCopy.Status.MigrationState.TargetState.Pod = pod.Name
		vmiCopy.Status.MigrationState.TargetState.VirtualMachineInstanceUID = &vmi.UID
		vmiCopy.Status.MigrationState.TargetState.DomainNamespace = &vmi.Namespace
		vmiCopy.Status.MigrationState.TargetState.DomainName = &vmi.Name
		vmiCopy.Status.MigrationState.SourceNode = vmiCopy.Status.MigrationState.SourceState.Node
	}

	if migration.Status.MigrationState != nil {
		vmiCopy.Status.MigrationState.SourcePod = migration.Status.MigrationState.SourcePod
		vmiCopy.Status.MigrationState.SourcePersistentStatePVCName = migration.Status.MigrationState.SourcePersistentStatePVCName
		vmiCopy.Status.MigrationState.TargetPersistentStatePVCName = migration.Status.MigrationState.TargetPersistentStatePVCName
	}

	// By setting this label, virt-handler on the target node will receive
	// the vmi and prepare the local environment for the migration
	if vmiCopy.ObjectMeta.Labels == nil {
		vmiCopy.ObjectMeta.Labels = make(map[string]string)
	}
	vmiCopy.ObjectMeta.Labels[virtv1.MigrationTargetNodeNameLabel] = pod.Spec.NodeName

	if controller.VMIHasHotplugVolumes(vmiCopy) {
		attachmentPods, err := controller.AttachmentPods(pod, c.podIndexer)
		if err != nil {
			return fmt.Errorf(failedGetAttractionPodsFmt, err)
		}
		if len(attachmentPods) > 0 {
			log.Log.Object(migration).Infof("Target attachment pod for vmi %s/%s: %s", vmiCopy.Namespace, vmiCopy.Name, string(attachmentPods[0].UID))
			vmiCopy.Status.MigrationState.TargetAttachmentPodUID = attachmentPods[0].UID
		} else {
			return fmt.Errorf("target attachment pod not found")
		}
	}

	if err := c.matchMigrationPolicy(vmiCopy); err != nil {
		return fmt.Errorf("failed to match migration policy: %v", err)
	}

	if controller.VMIHasHotplugCPU(vmi) && vmi.IsCPUDedicated() {
		cpuLimitsCount, err := getTargetPodLimitsCount(pod)
		if err != nil {
			return err
		}
		vmiCopy.ObjectMeta.Labels[virtv1.VirtualMachinePodCPULimitsLabel] = strconv.Itoa(int(cpuLimitsCount))
	}

	if controller.VMIHasHotplugMemory(vmi) {
		memoryReq, err := getTargetPodMemoryRequests(pod)
		if err != nil {
			return err
		}
		vmiCopy.ObjectMeta.Labels[virtv1.VirtualMachinePodMemoryRequestsLabel] = memoryReq
	}

	if backendStoragePVC := backendstorage.PVCForMigrationTarget(c.pvcStore, migration); backendStoragePVC != nil {
		bs := backendstorage.NewBackendStorage(c.clientset, c.clusterConfig, c.storageClassStore, c.storageProfileStore, c.pvcStore)
		bs.UpdateVolumeStatus(vmiCopy, backendStoragePVC)
	}

	if err := c.patchVMI(vmi, vmiCopy); err != nil {
		c.recorder.Event(migration, k8sv1.EventTypeWarning, controller.FailedHandOverPodReason, fmt.Sprintf("Failed to set MigrationStat in VMI status. :%v", err))
		return err
	}

	c.addHandOffKey(controller.MigrationKey(migration))
	log.Log.Object(vmi).Infof("Handed off migration %s/%s to target virt-handler.", migration.Namespace, migration.Name)
	c.recorder.Eventf(migration, k8sv1.EventTypeNormal, controller.SuccessfulHandOverPodReason, "Migration target pod is ready for preparation by virt-handler.")
	return nil
}

func (c *Controller) updateTargetMemoryOverheadFromPod(vmi *virtv1.VirtualMachineInstance, pod *k8sv1.Pod) {
	if pod == nil || pod.Annotations == nil {
		return
	}
	overheadStr, exists := pod.Annotations[virtv1.MemoryOverheadAnnotationBytes]
	if !exists {
		return
	}
	overheadBytes, err := strconv.ParseInt(overheadStr, 10, 64)
	if err != nil {
		log.Log.Object(vmi).Warningf("Failed to parse memory overhead annotation: %v", err)
		return
	}
	overhead := resource.NewQuantity(overheadBytes, resource.BinarySI)
	vmi.Status.MigrationState.TargetMemoryOverhead = overhead
}

func (c *Controller) markMigrationAbortInVmiStatus(migration *virtv1.VirtualMachineInstanceMigration, vmi *virtv1.VirtualMachineInstance) error {

	if vmi.Status.MigrationState == nil {
		return fmt.Errorf("migration state is nil when trying to mark migration abortion in vmi status")
	}

	vmiCopy := vmi.DeepCopy()

	vmiCopy.Status.MigrationState.AbortRequested = true
	if !equality.Semantic.DeepEqual(vmi.Status, vmiCopy.Status) {

		newStatus := vmiCopy.Status
		oldStatus := vmi.Status
		patchBytes, err := patch.New(
			patch.WithTest("/status", oldStatus),
			patch.WithReplace("/status", newStatus),
		).GeneratePayload()
		if err != nil {
			return err
		}

		_, err = c.clientset.VirtualMachineInstance(vmi.Namespace).Patch(context.Background(), vmi.Name, types.JSONPatchType, patchBytes, v1.PatchOptions{})
		if err != nil {
			msg := fmt.Sprintf("failed to set MigrationState in VMI status. :%v", err)
			c.recorder.Event(migration, k8sv1.EventTypeWarning, controller.FailedAbortMigrationReason, msg)
			return fmt.Errorf("%s", msg)
		}
		log.Log.Object(vmi).Infof("Signaled migration %s/%s to be aborted.", migration.Namespace, migration.Name)
		c.recorder.Eventf(migration, k8sv1.EventTypeNormal, controller.SuccessfulAbortMigrationReason, "Migration is ready to be canceled by virt-handler.")
	}

	return nil
}

func (c *Controller) handleTargetPodCreation(key string, migration *virtv1.VirtualMachineInstanceMigration, vmi *virtv1.VirtualMachineInstance, sourcePod *k8sv1.Pod) error {
	c.migrationStartLock.Lock()
	defer c.migrationStartLock.Unlock()

	// Don't start new migrations if we wait for cache updates on migration target pods
	if c.podExpectations.AllPendingCreations() > 0 {
		c.Queue.AddWithOpts(priorityqueue.AddOpts{Priority: migrationsutil.PriorityFromMigration(migration), After: 1 * time.Second}, key)
		return nil
	} else if controller.VMIActivePodsCount(vmi, c.podIndexer) > 1 {
		log.Log.Object(migration).Infof("Waiting to schedule target pod for migration because there are already multiple pods running for vmi %s/%s", vmi.Namespace, vmi.Name)
		c.Queue.AddWithOpts(priorityqueue.AddOpts{Priority: migrationsutil.PriorityFromMigration(migration), After: 1 * time.Second}, key)
		return nil

	}

	// Don't start new migrations if we wait for migration object updates because of new target pods
	runningMigrations, err := c.findRunningMigrations()
	if err != nil {
		return fmt.Errorf("failed to determin the number of running migrations: %v", err)
	}
	log.Log.V(3).Infof("number of running migrations: %d", len(runningMigrations))

	// XXX: Make this configurable, think about limit per node, bandwidth per migration, and so on.
	if len(runningMigrations) >= int(*c.clusterConfig.GetMigrationConfiguration().ParallelMigrationsPerCluster) {
		log.Log.Object(migration).Infof("Waiting to schedule target pod for vmi [%s/%s] migration because total running parallel migration count [%d] is currently at the global cluster limit.", vmi.Namespace, vmi.Name, len(runningMigrations))
		// The controller is busy with active migrations, mark ourselves as low priority to give more cycles to those
		priority := migrationsutil.PriorityFromMigration(migration)
		delay := getRequeueDelayForPriority(*priority)
		c.Queue.AddWithOpts(priorityqueue.AddOpts{Priority: priority, After: delay}, key)

		return nil
	}

	outboundMigrations := c.outboundMigrationsOnNode(vmi.Status.NodeName, runningMigrations)
	if outboundMigrations >= int(*c.clusterConfig.GetMigrationConfiguration().ParallelOutboundMigrationsPerNode) {
		// Let's ensure that we only have two outbound migrations per node
		// XXX: Make this configurable, think about inbound migration limit, bandwidth per migration, and so on.
		log.Log.Object(migration).Infof("Waiting to schedule target pod for vmi [%s/%s] migration because total running parallel outbound migrations on target node [%d] has hit outbound migrations per node limit.", vmi.Namespace, vmi.Name, outboundMigrations)
		// The controller is busy with active migrations, mark ourselves as low priority to give more cycles to those
		priority := migrationsutil.PriorityFromMigration(migration)
		delay := getRequeueDelayForPriority(*priority)
		c.Queue.AddWithOpts(priorityqueue.AddOpts{Priority: priority, After: delay}, key)
		return nil
	}

	// migration was accepted into the system, now see if we
	// should create the target pod
	if vmi.IsRunning() || migration.IsDecentralizedTarget() {
		err = c.handleBackendStorage(migration, vmi)
		if err != nil {
			return err
		}
		return c.createTargetPod(migration, vmi, sourcePod)
	}
	log.Log.Object(vmi).V(5).Info("target pod not created because vmi is not running and migration is not decentralized target migration")
	return nil
}

func getRequeueDelayForPriority(priority int) time.Duration {
	switch {
	case priority >= migrationsutil.QueuePrioritySystemCritical:
		return 1 * time.Second
	case priority >= migrationsutil.QueuePriorityUserTriggered:
		return 3 * time.Second
	default:
		return 5 * time.Second // the lowest as it was before
	}
}

func (c *Controller) handleBackendStorage(migration *virtv1.VirtualMachineInstanceMigration, vmi *virtv1.VirtualMachineInstance) error {
	if !backendstorage.IsBackendStorageNeeded(vmi) {
		return nil
	}
	if migration.Status.MigrationState == nil {
		migration.Status.MigrationState = &virtv1.VirtualMachineInstanceMigrationState{}
	}
	// Set source PVC when: local migration, or a previous decentralized source migration completed (for MigrationHandoff).
	// Decentralized target VMIs do not have the source backend PVC locally; it is created in the target namespace instead.
	if !migration.IsDecentralizedTarget() || vmi.IsMigrationCompleted() {
		migration.Status.MigrationState.SourcePersistentStatePVCName = backendstorage.CurrentPVCName(vmi)
		if migration.Status.MigrationState.SourcePersistentStatePVCName == "" {
			return fmt.Errorf("no backend-storage PVC found in VMI volume status")
		}
	}

	pvc := backendstorage.PVCForMigrationTarget(c.pvcStore, migration)
	if pvc != nil {
		migration.Status.MigrationState.TargetPersistentStatePVCName = pvc.Name
	}
	if migration.Status.MigrationState.TargetPersistentStatePVCName != "" {
		// backend storage pvc has already been created or has ReadWriteMany access-mode
		return nil
	}
	bs := backendstorage.NewBackendStorage(c.clientset, c.clusterConfig, c.storageClassStore, c.storageProfileStore, c.pvcStore)
	key := controller.MigrationKey(migration)
	c.pvcExpectations.ExpectCreations(key, 1)
	backendStoragePVC, err := bs.CreatePVCForMigrationTarget(vmi, migration.Name)
	if err != nil {
		c.pvcExpectations.CreationObserved(key)
		return err
	}
	migration.Status.MigrationState.TargetPersistentStatePVCName = backendStoragePVC.Name
	if migration.Status.MigrationState.SourcePersistentStatePVCName == migration.Status.MigrationState.TargetPersistentStatePVCName {
		// The PVC is shared between source and target, satisfy the expectation since the creation will never happen
		c.pvcExpectations.CreationObserved(key)
	}

	return nil
}

func (c *Controller) createAttachmentPod(migration *virtv1.VirtualMachineInstanceMigration, vmi *virtv1.VirtualMachineInstance, virtLauncherPod *k8sv1.Pod) error {
	sourcePod, err := controller.CurrentVMIPod(vmi, c.podIndexer)
	if err != nil {
		return fmt.Errorf("failed to get current VMI pod: %v", err)
	}

	volumes := storagetypes.GetHotplugVolumes(vmi, sourcePod)

	volumeNamesPVCMap, err := storagetypes.VirtVolumesToPVCMap(volumes, c.pvcStore, virtLauncherPod.Namespace)
	if err != nil {
		return fmt.Errorf("failed to get PVC map: %v", err)
	}

	// Reset the hotplug volume statuses to enforce mount
	vmiCopy := vmi.DeepCopy()
	vmiCopy.Status.VolumeStatus = []virtv1.VolumeStatus{}
	attachmentPodTemplate, err := c.templateService.RenderHotplugAttachmentPodTemplate(volumes, virtLauncherPod, vmiCopy, volumeNamesPVCMap)
	if err != nil {
		return fmt.Errorf("failed to render attachment pod template: %v", err)
	}

	if attachmentPodTemplate.ObjectMeta.Labels == nil {
		attachmentPodTemplate.ObjectMeta.Labels = make(map[string]string)
	}

	if attachmentPodTemplate.ObjectMeta.Annotations == nil {
		attachmentPodTemplate.ObjectMeta.Annotations = make(map[string]string)
	}

	attachmentPodTemplate.ObjectMeta.Labels[virtv1.MigrationJobLabel] = string(migration.UID)
	attachmentPodTemplate.ObjectMeta.Annotations[virtv1.MigrationJobNameAnnotation] = migration.Name

	key := controller.MigrationKey(migration)
	c.podExpectations.ExpectCreations(key, 1)

	attachmentPod, err := c.clientset.CoreV1().Pods(vmi.GetNamespace()).Create(context.Background(), attachmentPodTemplate, v1.CreateOptions{})
	if err != nil {
		c.podExpectations.CreationObserved(key)
		c.recorder.Eventf(vmi, k8sv1.EventTypeWarning, controller.FailedCreatePodReason, "Error creating attachment pod: %v", err)
		return fmt.Errorf("failed to create attachment pod: %v", err)
	}
	c.recorder.Eventf(migration, k8sv1.EventTypeNormal, controller.SuccessfulCreatePodReason, "Created attachment pod %s", attachmentPod.Name)
	return nil
}

func isPodPendingUnschedulable(pod *k8sv1.Pod) bool {

	if pod.Status.Phase != k8sv1.PodPending || pod.DeletionTimestamp != nil {
		return false
	}

	for _, condition := range pod.Status.Conditions {
		if condition.Type == k8sv1.PodScheduled &&
			condition.Status == k8sv1.ConditionFalse &&
			condition.Reason == k8sv1.PodReasonUnschedulable {

			return true
		}
	}
	return false
}

func timeSinceCreationSeconds(objectMeta *metav1.ObjectMeta) int64 {

	now := time.Now().UTC().Unix()
	creationTime := objectMeta.CreationTimestamp.Time.UTC().Unix()
	seconds := max(now-creationTime, 0)

	return seconds
}

func (c *Controller) deleteTimedOutTargetPod(migration *virtv1.VirtualMachineInstanceMigration, vmi *virtv1.VirtualMachineInstance, pod *k8sv1.Pod, message string) error {

	migrationKey, err := controller.KeyFunc(migration)
	if err != nil {
		return err
	}

	c.podExpectations.ExpectDeletions(migrationKey, []string{controller.PodKey(pod)})
	err = c.clientset.CoreV1().Pods(vmi.Namespace).Delete(context.Background(), pod.Name, v1.DeleteOptions{})
	if err != nil {
		c.podExpectations.DeletionObserved(migrationKey, controller.PodKey(pod))
		c.recorder.Eventf(migration, k8sv1.EventTypeWarning, controller.FailedDeletePodReason, "Error deleted migration target pod: %v", err)
		return fmt.Errorf("failed to delete vmi migration target pod that reached pending pod timeout period.: %v", err)
	}
	log.Log.Object(vmi).Infof("Deleted pending migration target pod with uuid %s for migration %s with uuid %s with reason [%s]", string(pod.UID), migration.Name, string(migration.UID), message)
	c.recorder.Event(migration, k8sv1.EventTypeNormal, controller.SuccessfulDeletePodReason, message)
	return nil
}

func (c *Controller) getUnschedulablePendingTimeoutSeconds(migration *virtv1.VirtualMachineInstanceMigration) int64 {
	timeout := c.unschedulablePendingTimeoutSeconds
	customTimeoutStr, ok := migration.Annotations[virtv1.MigrationUnschedulablePodTimeoutSecondsAnnotation]
	if !ok {
		return timeout
	}

	newTimeout, err := strconv.Atoi(customTimeoutStr)
	if err != nil {
		log.Log.Object(migration).Reason(err).Errorf("Unable to parse unschedulable pending timeout value for migration")
		return timeout
	}

	return int64(newTimeout)
}

func (c *Controller) getCatchAllPendingTimeoutSeconds(migration *virtv1.VirtualMachineInstanceMigration) int64 {
	timeout := c.catchAllPendingTimeoutSeconds
	customTimeoutStr, ok := migration.Annotations[virtv1.MigrationPendingPodTimeoutSecondsAnnotation]
	if !ok {
		return timeout
	}

	newTimeout, err := strconv.Atoi(customTimeoutStr)
	if err != nil {
		log.Log.Object(migration).Reason(err).Errorf("Unable to parse catch all pending timeout value for migration")
		return timeout
	}

	return int64(newTimeout)
}

func (c *Controller) handleVMBackup(migration *virtv1.VirtualMachineInstanceMigration, vmi *virtv1.VirtualMachineInstance) (bool, error) {
	conditionManager := controller.NewVirtualMachineInstanceMigrationConditionManager()
	if !migrationsutil.IsBackupInProgress(vmi) {
		conditionManager.RemoveCondition(migration, virtv1.VirtualMachineInstanceMigrationBlockedByBackup)
		return false, nil
	}

	if migration.Spec.Priority != nil && *migration.Spec.Priority == virtv1.PrioritySystemCritical {
		if !conditionManager.HasCondition(migration, virtv1.VirtualMachineInstanceMigrationBlockedByBackup) {
			if err := c.abortBackupForCriticalMigration(migration, vmi); err != nil {
				return true, err
			}
		}
		c.setBlockedByBackupCondition(migration, fmt.Sprintf(migrationBlockedByBackupAbortingMsgFmt, vmi.Status.ChangedBlockTracking.BackupStatus.BackupName))
	} else {
		c.setBlockedByBackupCondition(migration, fmt.Sprintf(migrationBlockedByBackupWaitingMsgFmt, vmi.Status.ChangedBlockTracking.BackupStatus.BackupName))
	}

	migrationKey, err := controller.KeyFunc(migration)
	if err != nil {
		return true, err
	}

	priority := migrationsutil.PriorityFromMigration(migration)
	delay := getRequeueDelayForPriority(*priority)
	c.Queue.AddWithOpts(priorityqueue.AddOpts{Priority: priority, After: delay}, migrationKey)

	return true, nil
}

func (c *Controller) abortBackupForCriticalMigration(migration *virtv1.VirtualMachineInstanceMigration, vmi *virtv1.VirtualMachineInstance) error {
	backupStatus := vmi.Status.ChangedBlockTracking.BackupStatus
	if backupStatus == nil {
		return nil
	}
	backupOptions := &backupv1.BackupOptions{
		BackupName:      backupStatus.BackupName,
		Cmd:             backupv1.Abort,
		BackupStartTime: backupStatus.StartTimestamp,
	}
	err := c.clientset.VirtualMachineInstance(vmi.Namespace).Backup(context.Background(), vmi.Name, backupOptions)
	if err != nil {
		log.Log.Object(vmi).Reason(err).Error("failed to abort backup for critical migration")
		c.recorder.Eventf(migration, k8sv1.EventTypeWarning, "BackupAbortFailed",
			"Failed to abort backup %s for critical migration: %v", backupStatus.BackupName, err)
		return err
	}
	c.recorder.Eventf(migration, k8sv1.EventTypeNormal, "BackupAbortedForMigration",
		migrationBlockedByBackupAbortingMsgFmt, backupStatus.BackupName)
	return nil
}

func (c *Controller) setBlockedByBackupCondition(migration *virtv1.VirtualMachineInstanceMigration, message string) {
	conditionManager := controller.NewVirtualMachineInstanceMigrationConditionManager()
	condition := virtv1.VirtualMachineInstanceMigrationCondition{
		Type:          virtv1.VirtualMachineInstanceMigrationBlockedByBackup,
		Status:        k8sv1.ConditionTrue,
		LastProbeTime: v1.Now(),
		Reason:        "BackupInProgress",
		Message:       message,
	}
	conditionManager.UpdateCondition(migration, &condition)
}

func (c *Controller) getUtilityVolumesTimeoutSeconds(migration *virtv1.VirtualMachineInstanceMigration) int64 {
	migrationConfig := c.clusterConfig.GetMigrationConfiguration()
	if migrationConfig == nil || migrationConfig.UtilityVolumesTimeout == nil {
		return virtconfig.MigrationUtilityVolumesTimeoutSeconds
	}
	timeout := *migrationConfig.UtilityVolumesTimeout

	if customTimeoutStr, ok := migration.Annotations[virtv1.MigrationUtilityVolumesTimeoutSecondsAnnotation]; ok {
		if newTimeout, err := strconv.Atoi(customTimeoutStr); err == nil {
			timeout = int64(newTimeout)
		} else {
			log.Log.Object(migration).Reason(err).Errorf("Unable to parse utility volumes timeout value for migration")
		}
	}

	return timeout
}

func (c *Controller) handleUtilityVolumes(migrationCopy *virtv1.VirtualMachineInstanceMigration, vmi *virtv1.VirtualMachineInstance) (bool, error) {
	conditionManager := controller.NewVirtualMachineInstanceMigrationConditionManager()
	if !controller.VMIHasUtilityVolumes(vmi) {
		conditionManager.RemoveCondition(migrationCopy, virtv1.VirtualMachineInstanceMigrationBlockedByUtilityVolumes)
		return false, nil
	}

	migrationKey, err := controller.KeyFunc(migrationCopy)
	if err != nil {
		return false, err
	}

	utilityVolumesTimeout := c.getUtilityVolumesTimeoutSeconds(migrationCopy)
	secondsSpentWaiting := timeSinceCreationSeconds(&migrationCopy.ObjectMeta)

	if secondsSpentWaiting >= utilityVolumesTimeout {
		c.recorder.Eventf(
			migrationCopy,
			k8sv1.EventTypeWarning,
			controller.FailedMigrationReason,
			"Migration timeout waiting for utility volumes to detach from VMI [%s/%s]. Utility volumes still present after %d seconds.",
			vmi.Namespace, vmi.Name, secondsSpentWaiting)
		log.Log.Object(migrationCopy).Warningf("Migration timeout waiting for utility volumes to detach from VMI [%s/%s].", vmi.Namespace, vmi.Name)
		migrationCopy.Status.Phase = virtv1.MigrationFailed
		return true, nil
	}

	c.recorder.Eventf(
		migrationCopy,
		k8sv1.EventTypeWarning,
		controller.UtilityVolumeMigrationPendingReason,
		"Migration waiting for utility volumes to detach from VMI [%s/%s]. Will timeout in %d seconds.",
		vmi.Namespace, vmi.Name, utilityVolumesTimeout-secondsSpentWaiting)
	log.Log.Object(migrationCopy).V(3).Infof("Migration waiting for utility volumes to detach from VMI [%s/%s].", vmi.Namespace, vmi.Name)

	if !conditionManager.HasCondition(migrationCopy, virtv1.VirtualMachineInstanceMigrationBlockedByUtilityVolumes) {
		condition := virtv1.VirtualMachineInstanceMigrationCondition{
			Type:          virtv1.VirtualMachineInstanceMigrationBlockedByUtilityVolumes,
			Status:        k8sv1.ConditionTrue,
			LastProbeTime: v1.Now(),
			Reason:        "UtilityVolumesPresent",
			Message:       fmt.Sprintf("Migration is waiting for utility volumes to detach. Will timeout in %d seconds.", utilityVolumesTimeout-secondsSpentWaiting),
		}
		migrationCopy.Status.Conditions = append(migrationCopy.Status.Conditions, condition)
	}

	delay := time.Second * time.Duration(utilityVolumesTimeout-secondsSpentWaiting)
	c.Queue.AddWithOpts(priorityqueue.AddOpts{Priority: new(migrationsutil.QueuePriorityRunning), After: delay}, migrationKey)

	return true, nil
}

func (c *Controller) handlePendingPodTimeout(migration *virtv1.VirtualMachineInstanceMigration, vmi *virtv1.VirtualMachineInstance, pod *k8sv1.Pod) error {

	if pod.Status.Phase != k8sv1.PodPending || pod.DeletionTimestamp != nil || pod.CreationTimestamp.IsZero() {
		// only check if timeout has occurred if pod is pending and not already marked for deletion
		return nil
	}

	migrationKey, err := controller.KeyFunc(migration)
	if err != nil {
		return err
	}

	unschedulableTimeout := c.getUnschedulablePendingTimeoutSeconds(migration)
	catchAllTimeout := c.getCatchAllPendingTimeoutSeconds(migration)
	secondsSpentPending := timeSinceCreationSeconds(&pod.ObjectMeta)

	if isPodPendingUnschedulable(pod) {
		c.alertIfHostModelIsUnschedulable(vmi, pod)
		c.recorder.Eventf(
			migration,
			k8sv1.EventTypeWarning,
			controller.MigrationTargetPodUnschedulable,
			"Migration target pod for VMI [%s/%s] is currently unschedulable.", vmi.Namespace, vmi.Name)
		log.Log.Object(migration).Warningf("Migration target pod for VMI [%s/%s] is currently unschedulable.", vmi.Namespace, vmi.Name)
		if secondsSpentPending >= unschedulableTimeout {
			return c.deleteTimedOutTargetPod(migration, vmi, pod, fmt.Sprintf("unschedulable pod %s/%s timeout period exceeded", pod.Namespace, pod.Name))
		} else {
			// Make sure we check this again after some time
			delay := time.Second * time.Duration(unschedulableTimeout-secondsSpentPending)
			c.Queue.AddWithOpts(priorityqueue.AddOpts{Priority: new(migrationsutil.QueuePriorityRunning), After: delay}, migrationKey)
		}
	}

	if secondsSpentPending >= catchAllTimeout {
		return c.deleteTimedOutTargetPod(migration, vmi, pod, fmt.Sprintf("pending pod %s/%s timeout period exceeded", pod.Namespace, pod.Name))
	} else {
		// Make sure we check this again after some time
		delay := time.Second * time.Duration(catchAllTimeout-secondsSpentPending)
		c.Queue.AddWithOpts(priorityqueue.AddOpts{Priority: new(migrationsutil.QueuePriorityRunning), After: delay}, migrationKey)
	}

	return nil
}

func (c *Controller) sync(key string, migration *virtv1.VirtualMachineInstanceMigration, vmi *virtv1.VirtualMachineInstance, pods []*k8sv1.Pod) error {

	var pod *k8sv1.Pod = nil
	targetPodExists := len(pods) > 0
	if targetPodExists {
		pod = pods[0]
	}

	if vmiDeleted := vmi == nil || vmi.DeletionTimestamp != nil; vmiDeleted {
		return nil
	}

	if migrationFinalizedOnVMI := vmi.IsMigrationSynchronized(migration) && vmi.Status.MigrationState.MigrationUID == migration.UID &&
		vmi.Status.MigrationState.Completed; migrationFinalizedOnVMI {
		return nil
	}

	canMigrate, err := c.canMigrateVMI(migration, vmi)
	if err != nil {
		return err
	}

	if !canMigrate {
		return fmt.Errorf("vmi is ineligible for migration because another migration job is running")
	}

	switch migration.Status.Phase {
	case virtv1.MigrationPending:
		if migration.DeletionTimestamp != nil {
			return c.handlePreHandoffMigrationCancel(migration, vmi, pod)
		}
		if err = c.handleMigrationBackoff(key, vmi, migration); errors.Is(err, migrationBackoffError) {
			warningMsg := fmt.Sprintf("backoff migrating vmi %s/%s", vmi.Namespace, vmi.Name)
			c.recorder.Event(vmi, k8sv1.EventTypeWarning, err.Error(), warningMsg)
			return nil
		}

		if controller.VMIHasUtilityVolumes(vmi) {
			return nil
		}

		if !migration.IsLocalOrDecentralizedTarget() {
			return nil
		}
		if !targetPodExists {
			var sourcePod *k8sv1.Pod
			var err error
			if !migration.IsDecentralized() {
				log.Log.Object(vmi).V(5).Info("regular migration creating target pod in same namespace as source")
				sourcePod, err = controller.CurrentVMIPod(vmi, c.podIndexer)
				if err != nil {
					log.Log.Reason(err).Error("Failed to fetch pods for namespace from cache.")
					return err
				}
				if !controller.PodExists(sourcePod) {
					// for instance sudden deletes can cause this. In this
					// case we don't have to do anything in the creation flow anymore.
					// Once the VMI is in a final state or deleted the migration
					// will be marked as failed too.
					return nil
				}
			} else {
				log.Log.Object(vmi).V(5).Info("decentralized migration creating target pod in vmi namespace, source pod based on target VMI")
				vmiCopy := vmi.DeepCopy()
				if tpm.HasPersistentDevice(&vmiCopy.Spec) {
					// This is a decentralized target, generate the source pod template, we don't care about
					// the backend-storage PVC here because it will be created in the target namespace/cluster.
					// this is purely a fake source pod template.
					vmiCopy.Spec.Domain.Devices.TPM.Enabled = new(false)
				}
				if backendstorage.HasPersistentEFI(&vmiCopy.Spec) {
					// This is a decentralized target, generate the source pod template, we don't care about
					// the backend-storage PVC here because it will be created in the target namespace/cluster.
					// this is purely a fake source pod template.
					vmiCopy.Spec.Domain.Firmware.Bootloader.EFI.Persistent = new(false)
				}
				sourcePod, err = c.templateService.RenderLaunchManifest(vmiCopy)
				if err != nil {
					return fmt.Errorf("failed to render fake source pod launch manifest: %v", err)
				}
			}
			// patch VMI annotations and set RuntimeUser in preparation for target pod creation
			patches := c.setupVMIRuntimeUser(vmi)
			if !patches.IsEmpty() {
				patchBytes, err := patches.GeneratePayload()
				if err != nil {
					return err
				}
				vmi, err = c.clientset.VirtualMachineInstance(vmi.Namespace).Patch(context.Background(), vmi.Name, types.JSONPatchType, patchBytes, v1.PatchOptions{})
				if err != nil {
					return fmt.Errorf("failed to set VMI RuntimeUser: %v", err)
				}
			}
			return c.handleTargetPodCreation(key, migration, vmi, sourcePod)
		} else if controller.IsPodReady(pod) {
			if controller.VMIHasHotplugVolumes(vmi) {
				attachmentPods, err := controller.AttachmentPods(pod, c.podIndexer)
				if err != nil {
					return fmt.Errorf(failedGetAttractionPodsFmt, err)
				}
				if len(attachmentPods) == 0 {
					log.Log.Object(migration).V(5).Infof("Creating attachment pod for vmi %s/%s on node %s", vmi.Namespace, vmi.Name, pod.Spec.NodeName)
					return c.createAttachmentPod(migration, vmi, pod)
				}
			}
		} else {
			return c.handlePendingPodTimeout(migration, vmi, pod)
		}
	case virtv1.MigrationScheduling:
		if migration.DeletionTimestamp != nil {
			return c.handlePreHandoffMigrationCancel(migration, vmi, pod)
		}

		if migration.IsLocalOrDecentralizedSource() && vmi.IsRunning() {
			if err := c.updateVMIMigrationSourceWithPodInfo(migration, vmi); err != nil {
				return err
			}
		}
		if targetPodExists {
			return c.handlePendingPodTimeout(migration, vmi, pod)
		}

	case virtv1.MigrationScheduled:
		if migration.DeletionTimestamp != nil && !c.isMigrationHandedOff(migration, vmi) {
			return c.handlePreHandoffMigrationCancel(migration, vmi, pod)
		}

		// once target pod is running, then alert the VMI of the migration by
		// setting the target and source nodes. This kicks off the preparation stage.
		if targetPodExists && controller.IsPodReady(pod) {
			if err := c.updateTargetPodNetworkInfo(vmi, pod); err != nil {
				return err
			}
			return c.handleTargetPodHandoff(migration, vmi, pod)
		}
	case virtv1.MigrationPreparingTarget, virtv1.MigrationTargetReady:
		if migration.IsLocalOrDecentralizedTarget() && (!targetPodExists || controller.PodIsDown(pod)) &&
			vmi.IsMigrationSynchronized(migration) &&
			vmi.Status.MigrationState.StartTimestamp == nil &&
			!vmi.Status.MigrationState.Failed &&
			!vmi.Status.MigrationState.Completed {

			err = c.handleMarkMigrationFailedOnVMI(migration, vmi)
			if err != nil {
				return err
			}
		}
		return nil
	case virtv1.MigrationFailed:
		if migration.IsLocalOrDecentralizedTarget() &&
			vmi.IsMigrationSynchronized(migration) &&
			!vmi.Status.MigrationState.Failed {

			err = c.handleMarkMigrationFailedOnVMI(migration, vmi)
			if err != nil {
				return err
			}
		}
		return nil

	case virtv1.MigrationRunning:
		if migration.DeletionTimestamp != nil && vmi.IsMigrationSynchronized(migration) {
			err = c.markMigrationAbortInVmiStatus(migration, vmi)
			if err != nil {
				return err
			}
		}
	case virtv1.MigrationWaitingForSync:
		// Waiting for sync, setup vmi migration target status
		origVMI := vmi.DeepCopy()
		c.initializeMigrateTargetState(migration, vmi)
		return c.patchVMI(origVMI, vmi)
	case virtv1.MigrationSynchronizing:
		origVMI := vmi.DeepCopy()
		c.initializeMigrateSourceState(migration, vmi)
		return c.patchVMI(origVMI, vmi)
	}
	return nil
}

func (c *Controller) setupVMIRuntimeUser(vmi *virtv1.VirtualMachineInstance) *patch.PatchSet {
	patchSet := patch.New()
	if !c.clusterConfig.RootEnabled() {
		// The cluster is configured for non-root VMs, ensure the VMI is non-root.
		// If the VMI is root, the migration will be a root -> non-root migration.
		if vmi.Status.RuntimeUser != util.NonRootUID {
			patchSet.AddOption(patch.WithReplace("/status/runtimeUser", util.NonRootUID))
		}

		// This is required in order to be able to update from v0.43-v0.51 to v0.52+
		if vmi.Annotations == nil {
			patchSet.AddOption(patch.WithAdd("/metadata/annotations", map[string]string{virtv1.DeprecatedNonRootVMIAnnotation: "true"}))
		} else if _, ok := vmi.Annotations[virtv1.DeprecatedNonRootVMIAnnotation]; !ok {
			patchSet.AddOption(patch.WithAdd(fmt.Sprintf("/metadata/annotations/%s", patch.EscapeJSONPointer(virtv1.DeprecatedNonRootVMIAnnotation)), "true"))
		}
	} else {
		// The cluster is configured for root VMs, ensure the VMI is root.
		// If the VMI is non-root, the migration will be a non-root -> root migration.
		if vmi.Status.RuntimeUser != util.RootUser {
			patchSet.AddOption(patch.WithReplace("/status/runtimeUser", util.RootUser))
		}

		if _, ok := vmi.Annotations[virtv1.DeprecatedNonRootVMIAnnotation]; ok {
			patchSet.AddOption(patch.WithRemove(fmt.Sprintf("/metadata/annotations/%s", patch.EscapeJSONPointer(virtv1.DeprecatedNonRootVMIAnnotation))))
		}
	}
	return patchSet
}

func (c *Controller) listMatchingTargetPods(migration *virtv1.VirtualMachineInstanceMigration, vmi *virtv1.VirtualMachineInstance) ([]*k8sv1.Pod, error) {
	objs, err := c.podIndexer.ByIndex(vmiPodIndex, string(vmi.UID))
	if err != nil {
		return nil, err
	}

	var pods []*k8sv1.Pod
	for _, obj := range objs {
		pod := obj.(*k8sv1.Pod)
		if value, ok := pod.Labels[virtv1.MigrationJobLabel]; ok && value == string(migration.UID) {
			if value, ok := pod.Labels[virtv1.AppLabel]; ok && value == "virt-launcher" {
				pods = append(pods, pod)
			}
		}
	}
	return pods, nil
}

func (c *Controller) addMigration(obj any) {
	c.enqueueMigration(obj)
}

func (c *Controller) deleteMigration(obj any) {
	c.enqueueMigration(obj)
}

func (c *Controller) updateMigration(_, curr any) {
	c.enqueueMigration(curr)
}

func (c *Controller) enqueueMigration(obj any) {
	logger := log.Log
	migration := obj.(*virtv1.VirtualMachineInstanceMigration)
	key, err := controller.KeyFunc(migration)
	if err != nil {
		logger.Object(migration).Reason(err).Error("Failed to extract key from migration.")
		return
	}
	// If the migration is running, it will default to the active priority.
	if migration.Status.Phase == virtv1.MigrationRunning {
		c.Queue.AddWithOpts(priorityqueue.AddOpts{Priority: new(migrationsutil.QueuePriorityRunning)}, key)
	} else {
		c.Queue.AddWithOpts(priorityqueue.AddOpts{Priority: migrationsutil.PriorityFromMigration(migration)}, key)
	}
}

func (c *Controller) getControllerOf(pod *k8sv1.Pod) *v1.OwnerReference {
	t := true
	return &v1.OwnerReference{
		Kind:               virtv1.VirtualMachineInstanceMigrationGroupVersionKind.Kind,
		Name:               pod.Annotations[virtv1.MigrationJobNameAnnotation],
		UID:                types.UID(pod.Labels[virtv1.MigrationJobLabel]),
		Controller:         &t,
		BlockOwnerDeletion: &t,
	}
}

// resolveControllerRef returns the controller referenced by a ControllerRef,
// or nil if the ControllerRef could not be resolved to a matching controller
// of the correct Kind.
func (c *Controller) resolveControllerRef(namespace string, controllerRef *v1.OwnerReference) *virtv1.VirtualMachineInstanceMigration {
	// We can't look up by UID, so look up by Name and then verify UID.
	// Don't even try to look up by Name if it's the wrong Kind.
	if controllerRef.Kind != virtv1.VirtualMachineInstanceMigrationGroupVersionKind.Kind {
		return nil
	}
	migration, exists, err := c.migrationIndexer.GetByKey(controller.NamespacedKey(namespace, controllerRef.Name))
	if err != nil {
		return nil
	}
	if !exists {
		return nil
	}

	if migration.(*virtv1.VirtualMachineInstanceMigration).UID != controllerRef.UID {
		// The controller we found with this Name is not the same one that the
		// ControllerRef points to.
		return nil
	}
	return migration.(*virtv1.VirtualMachineInstanceMigration)
}

// When a pod is created, enqueue the migration that manages it and update its podExpectations.
func (c *Controller) addPod(obj any) {
	pod := obj.(*k8sv1.Pod)

	if pod.DeletionTimestamp != nil {
		// on a restart of the controller manager, it's possible a new pod shows up in a state that
		// is already pending deletion. Prevent the pod from being a creation observation.
		c.deletePod(pod)
		return
	}

	controllerRef := c.getControllerOf(pod)
	migration := c.resolveControllerRef(pod.Namespace, controllerRef)
	if migration == nil {
		return
	}
	migrationKey, err := controller.KeyFunc(migration)
	if err != nil {
		return
	}
	log.Log.V(4).Object(pod).Infof("Pod created for key %s", migrationKey)
	c.podExpectations.CreationObserved(migrationKey)
	c.Queue.AddWithOpts(priorityqueue.AddOpts{Priority: new(migrationsutil.QueuePriorityRunning)}, migrationKey)
}

// When a pod is updated, figure out what migration manages it and wake them
// up. If the labels of the pod have changed we need to awaken both the old
// and new migration. old and cur must be *v1.Pod types.
func (c *Controller) updatePod(old, cur any) {
	curPod := cur.(*k8sv1.Pod)
	oldPod := old.(*k8sv1.Pod)
	if curPod.ResourceVersion == oldPod.ResourceVersion {
		// Periodic resync will send update events for all known pods.
		// Two different versions of the same pod will always have different RVs.
		return
	}

	labelChanged := !equality.Semantic.DeepEqual(curPod.Labels, oldPod.Labels)
	if curPod.DeletionTimestamp != nil {
		// having a pod marked for deletion is enough to count as a deletion expectation
		c.deletePod(curPod)
		if labelChanged {
			// we don't need to check the oldPod.DeletionTimestamp because DeletionTimestamp cannot be unset.
			c.deletePod(oldPod)
		}
		return
	}

	curControllerRef := c.getControllerOf(curPod)
	oldControllerRef := c.getControllerOf(oldPod)
	controllerRefChanged := !equality.Semantic.DeepEqual(curControllerRef, oldControllerRef)
	if controllerRefChanged && oldControllerRef != nil {
		// The ControllerRef was changed. Sync the old controller, if any.
		if migration := c.resolveControllerRef(oldPod.Namespace, oldControllerRef); migration != nil {
			c.enqueueMigration(migration)
		}
	}

	migration := c.resolveControllerRef(curPod.Namespace, curControllerRef)
	if migration == nil {
		return
	}
	log.Log.V(4).Object(curPod).Infof("Pod updated")
	migrationKey, err := controller.KeyFunc(migration)
	if err != nil {
		return
	}
	c.Queue.AddWithOpts(priorityqueue.AddOpts{Priority: new(migrationsutil.QueuePriorityRunning)}, migrationKey)
}

// When a resourceQuota is updated, figure out if there are pending migration in the namespace
// if there are we should push them into the queue to accelerate the target creation process
func (c *Controller) updateResourceQuota(_, cur any) {
	curResourceQuota := cur.(*k8sv1.ResourceQuota)
	log.Log.V(4).Object(curResourceQuota).Infof("ResourceQuota updated")
	objs, _ := c.migrationIndexer.ByIndex(cache.NamespaceIndex, curResourceQuota.Namespace)
	for _, obj := range objs {
		migration := obj.(*virtv1.VirtualMachineInstanceMigration)
		if migration.Status.Conditions == nil {
			continue
		}
		for _, cond := range migration.Status.Conditions {
			if cond.Type == virtv1.VirtualMachineInstanceMigrationRejectedByResourceQuota {
				c.enqueueMigration(migration)
			}
		}
	}
	return
}

// When a resourceQuota is deleted, figure out if there are pending migration in the namespace
// if there are we should push them into the queue to accelerate the target creation process
func (c *Controller) deleteResourceQuota(obj any) {
	resourceQuota := obj.(*k8sv1.ResourceQuota)
	log.Log.V(4).Object(resourceQuota).Infof("ResourceQuota deleted")
	objs, _ := c.migrationIndexer.ByIndex(cache.NamespaceIndex, resourceQuota.Namespace)
	for _, obj := range objs {
		migration := obj.(*virtv1.VirtualMachineInstanceMigration)
		if migration.Status.Conditions == nil {
			continue
		}
		for _, cond := range migration.Status.Conditions {
			if cond.Type == virtv1.VirtualMachineInstanceMigrationRejectedByResourceQuota {
				c.enqueueMigration(migration)
			}
		}
	}
	return
}

func (c *Controller) updateKubeVirt(org, cur any) {
	curKubevirt := cur.(*virtv1.KubeVirt)
	orgKubevirt := org.(*virtv1.KubeVirt)

	if !slices.Equal(curKubevirt.Status.SynchronizationAddresses, orgKubevirt.Status.SynchronizationAddresses) {
		// sync address was updated, update all active migrations
		for _, obj := range c.migrationIndexer.List() {
			migration, ok := obj.(*virtv1.VirtualMachineInstanceMigration)
			if !ok {
				log.Log.Errorf("found unknown object in migration store %v", obj)
				continue
			}
			if !migration.IsFinal() {
				c.enqueueMigration(migration)
			}
		}
	}
	return
}

// When a pod is deleted, enqueue the migration that manages the pod and update its podExpectations.
// obj could be an *v1.Pod, or a DeletionFinalStateUnknown marker item.
func (c *Controller) deletePod(obj any) {
	pod, ok := obj.(*k8sv1.Pod)

	// When a delete is dropped, the relist will notice a pod in the store not
	// in the list, leading to the insertion of a tombstone object which contains
	// the deleted key/value. Note that this value might be stale. If the pod
	// changed labels the new migration will not be woken up till the periodic resync.
	if !ok {
		tombstone, ok := obj.(cache.DeletedFinalStateUnknown)
		if !ok {
			log.Log.Reason(fmt.Errorf("couldn't get object from tombstone %+v", obj)).Error(failedToProcessDeleteNotificationErrMsg)
			return
		}
		pod, ok = tombstone.Obj.(*k8sv1.Pod)
		if !ok {
			log.Log.Reason(fmt.Errorf("tombstone contained object that is not a pod %#v", obj)).Error(failedToProcessDeleteNotificationErrMsg)
			return
		}
	}

	controllerRef := c.getControllerOf(pod)
	migration := c.resolveControllerRef(pod.Namespace, controllerRef)
	if migration == nil {
		return
	}
	migrationKey, err := controller.KeyFunc(migration)
	if err != nil {
		return
	}
	c.podExpectations.DeletionObserved(migrationKey, controller.PodKey(pod))
	c.enqueueMigration(migration)
}

func (c *Controller) addPVC(obj any) {
	pvc := obj.(*k8sv1.PersistentVolumeClaim)
	if pvc.DeletionTimestamp != nil {
		return
	}

	if !strings.Contains(pvc.Name, backendstorage.PVCPrefix) {
		return
	}
	migrationName, exists := pvc.Labels[virtv1.MigrationNameLabel]
	if !exists {
		return
	}
	migrationKey := controller.NamespacedKey(pvc.Namespace, migrationName)
	c.pvcExpectations.CreationObserved(migrationKey)
	c.Queue.AddWithOpts(priorityqueue.AddOpts{Priority: new(migrationsutil.QueuePriorityRunning)}, migrationKey)
}

type vmimCollection []*virtv1.VirtualMachineInstanceMigration

func (c vmimCollection) Len() int {
	return len(c)
}

func (c vmimCollection) Less(i, j int) bool {
	t1 := &c[i].CreationTimestamp
	t2 := &c[j].CreationTimestamp
	return t1.Before(t2)
}

func (c vmimCollection) Swap(i, j int) {
	c[i], c[j] = c[j], c[i]
}

func (c *Controller) garbageCollectFinalizedMigrations(vmi *virtv1.VirtualMachineInstance) error {
	var finalizedMigrations []*virtv1.VirtualMachineInstanceMigration

	migrations, err := c.listMigrationsMatchingVMI(vmi.Namespace, vmi.Name)
	if err != nil {
		return err
	}

	// Oldest first
	sort.Sort(vmimCollection(migrations))
	for _, migration := range migrations {
		if migration.IsFinal() && migration.DeletionTimestamp == nil {
			finalizedMigrations = append(finalizedMigrations, migration)
		}
	}

	// only keep the most recent 5 finalized migration objects
	garbageCollectionCount := len(finalizedMigrations) - defaultFinalizedMigrationGarbageCollectionBuffer

	if garbageCollectionCount <= 0 {
		return nil
	}

	for i := range garbageCollectionCount {
		mig := finalizedMigrations[i]
		oldPodName := ""
		if mig.Status.MigrationState != nil {
			// If the migration is a failed one, also garbage-collect its defunct target pod
			// If the migration is a successful one, also garbage-collect its defunct source pod
			// If the migration neither failed nor succeeded, be safe and do nothing
			if mig.Status.MigrationState.Failed {
				oldPodName = mig.Status.MigrationState.TargetPod
			} else if mig.Status.MigrationState.Completed {
				oldPodName = mig.Status.MigrationState.SourcePod
			}
		}

		if oldPodName != "" {
			err = c.clientset.CoreV1().Pods(vmi.Namespace).Delete(context.Background(), oldPodName, metav1.DeleteOptions{})
			if err != nil && k8serrors.IsNotFound(err) {
				// This is safe to ignore. It's possible in some
				// scenarios that the pod we're trying to garbage
				// collect has already disappeared. Let's log it
				// and suppress the error in this situation.
				log.Log.Reason(err).Infof("error encountered when garbage collecting pod object %s/%s", vmi.Namespace, oldPodName)
			} else if err != nil {
				return err
			}
		}

		err = c.clientset.VirtualMachineInstanceMigration(vmi.Namespace).Delete(context.Background(), mig.Name, v1.DeleteOptions{})
		if err != nil && k8serrors.IsNotFound(err) {
			// This is safe to ignore. It's possible in some
			// scenarios that the migration we're trying to garbage
			// collect has already disappeared. Let's log it
			// and suppress the error in this situation.
			log.Log.Reason(err).Infof("error encountered when garbage collecting migration object %s/%s", vmi.Namespace, mig.Name)
		} else if err != nil {
			return err
		}
	}

	return nil
}

// takes a namespace and returns all migrations listening for this vmi
func (c *Controller) listMigrationsMatchingVMI(namespace, name string) ([]*virtv1.VirtualMachineInstanceMigration, error) {
	objs, err := c.migrationIndexer.ByIndex(controller.ByVMINameIndex, fmt.Sprintf("%s/%s", namespace, name))
	if err != nil {
		return nil, err
	}
	var migrations []*virtv1.VirtualMachineInstanceMigration
	for _, obj := range objs {
		migrations = append(migrations, obj.(*virtv1.VirtualMachineInstanceMigration))
	}
	return migrations, nil
}

func (c *Controller) listBackoffEligibleMigrations(namespace string, name string) ([]*virtv1.VirtualMachineInstanceMigration, error) {
	var eligibleMigrations []*virtv1.VirtualMachineInstanceMigration
	migrations, err := c.listMigrationsMatchingVMI(namespace, name)
	if err != nil {
		return eligibleMigrations, err
	}

	for _, m := range migrations {
		_, isEvacuation := m.Annotations[virtv1.EvacuationMigrationAnnotation]
		_, isWorkload := m.Annotations[virtv1.WorkloadUpdateMigrationAnnotation]
		if isEvacuation || isWorkload {
			eligibleMigrations = append(eligibleMigrations, m)
		}
	}

	return eligibleMigrations, nil
}

func (c *Controller) addVMI(obj any) {
	vmi := obj.(*virtv1.VirtualMachineInstance)
	if vmi.DeletionTimestamp != nil {
		c.deleteVMI(vmi)
		return
	}

	migrations, err := c.listMigrationsMatchingVMI(vmi.Namespace, vmi.Name)
	if err != nil {
		return
	}
	for _, migration := range migrations {
		c.enqueueMigration(migration)
	}
}

func (c *Controller) updateVMI(old, cur any) {
	curVMI := cur.(*virtv1.VirtualMachineInstance)
	oldVMI := old.(*virtv1.VirtualMachineInstance)
	if curVMI.ResourceVersion == oldVMI.ResourceVersion {
		// Periodic resync will send update events for all known VMIs.
		// Two different versions of the same vmi will always
		// have different RVs.
		return
	}
	labelChanged := !equality.Semantic.DeepEqual(curVMI.Labels, oldVMI.Labels)
	if curVMI.DeletionTimestamp != nil {
		// having a DataVolume marked for deletion is enough
		// to count as a deletion expectation
		c.deleteVMI(curVMI)
		if labelChanged {
			// we don't need to check the oldVMI.DeletionTimestamp
			// because DeletionTimestamp cannot be unset.
			c.deleteVMI(oldVMI)
		}
		return
	}

	migrations, err := c.listMigrationsMatchingVMI(curVMI.Namespace, curVMI.Name)
	if err != nil {
		log.Log.Object(curVMI).Errorf("Error encountered during datavolume update: %v", err)
		return
	}
	for _, migration := range migrations {
		log.Log.V(4).Object(curVMI).Infof("vmi updated for migration %s", migration.Name)
		c.enqueueMigration(migration)
	}
}
func (c *Controller) deleteVMI(obj any) {
	vmi, ok := obj.(*virtv1.VirtualMachineInstance)
	// When a delete is dropped, the relist will notice a vmi in the store not
	// in the list, leading to the insertion of a tombstone object which contains
	// the deleted key/value. Note that this value might be stale. If the vmi
	// changed labels the new vmi will not be woken up till the periodic resync.
	if !ok {
		tombstone, ok := obj.(cache.DeletedFinalStateUnknown)
		if !ok {
			log.Log.Reason(fmt.Errorf("couldn't get object from tombstone %+v", obj)).Error(failedToProcessDeleteNotificationErrMsg)
			return
		}
		vmi, ok = tombstone.Obj.(*virtv1.VirtualMachineInstance)
		if !ok {
			log.Log.Reason(fmt.Errorf("tombstone contained object that is not a vmi %#v", obj)).Error(failedToProcessDeleteNotificationErrMsg)
			return
		}
	}
	migrations, err := c.listMigrationsMatchingVMI(vmi.Namespace, vmi.Name)
	if err != nil {
		return
	}
	for _, migration := range migrations {
		log.Log.V(4).Object(vmi).Infof("vmi deleted for migration %s", migration.Name)
		c.enqueueMigration(migration)
	}
}

func (c *Controller) outboundMigrationsOnNode(node string, runningMigrations []*virtv1.VirtualMachineInstanceMigration) int {
	sum := 0
	for _, migration := range runningMigrations {
		key := controller.NamespacedKey(migration.Namespace, migration.Spec.VMIName)
		if obj, exists, _ := c.vmiStore.GetByKey(key); exists {
			vmi := obj.(*virtv1.VirtualMachineInstance)
			if vmi.Status.NodeName == node || (vmi.Status.MigrationState != nil && vmi.Status.MigrationState.SourceNode == node) {
				sum++
			}
		}
	}
	return sum
}

// findRunningMigrations calculates how many migrations are running or in flight to be triggered to running
// Migrations which are in running phase are added alongside with migrations which are still pending but
// where we already see a target pod.
func (c *Controller) findRunningMigrations() ([]*virtv1.VirtualMachineInstanceMigration, error) {

	// Don't start new migrations if we wait for migration object updates because of new target pods
	notFinishedMigrations := migrationsutil.ListUnfinishedMigrations(c.migrationIndexer)
	var runningMigrations []*virtv1.VirtualMachineInstanceMigration
	for _, migration := range notFinishedMigrations {
		if migration.IsRunning() {
			runningMigrations = append(runningMigrations, migration)
			continue
		}
		key := controller.NamespacedKey(migration.Namespace, migration.Spec.VMIName)
		vmi, exists, err := c.vmiStore.GetByKey(key)
		if err != nil {
			return nil, err
		}
		if !exists {
			continue
		}
		pods, err := c.listMatchingTargetPods(migration, vmi.(*virtv1.VirtualMachineInstance))
		if err != nil {
			return nil, err
		}
		if len(pods) > 0 {
			runningMigrations = append(runningMigrations, migration)
		}
	}
	return runningMigrations, nil
}

func (c *Controller) getNodeForVMI(vmi *virtv1.VirtualMachineInstance) (*k8sv1.Node, error) {
	obj, exists, err := c.nodeStore.GetByKey(vmi.Status.NodeName)

	if err != nil {
		return nil, fmt.Errorf("cannot get nodes to migrate VMI with host-model CPU. error: %v", err)
	} else if !exists {
		return nil, fmt.Errorf("node \"%s\" associated with vmi \"%s\" does not exist", vmi.Status.NodeName, vmi.Name)
	}

	node := obj.(*k8sv1.Node)
	return node, nil
}

func (c *Controller) alertIfHostModelIsUnschedulable(vmi *virtv1.VirtualMachineInstance, targetPod *k8sv1.Pod) {
	fittingNodeFound := false

	if cpu := vmi.Spec.Domain.CPU; cpu == nil || cpu.Model != virtv1.CPUModeHostModel {
		return
	}

	requiredNodeLabels := map[string]string{}
	for key, value := range targetPod.Spec.NodeSelector {
		if strings.HasPrefix(key, virtv1.SupportedHostModelMigrationCPU) || strings.HasPrefix(key, virtv1.CPUFeatureLabel) {
			requiredNodeLabels[key] = value
		}
	}

	nodes := c.nodeStore.List()
	for _, nodeInterface := range nodes {
		node := nodeInterface.(*k8sv1.Node)

		if node.Name == vmi.Status.NodeName {
			continue // avoid checking the VMI's source node
		}

		if isNodeSuitableForHostModelMigration(node, requiredNodeLabels) {
			log.Log.Object(vmi).Infof("Node %s is suitable to run vmi %s host model cpu mode (more nodes may fit as well)", node.Name, vmi.Name)
			fittingNodeFound = true
			break
		}
	}

	if !fittingNodeFound {
		warningMsg := fmt.Sprintf("Migration cannot proceed since no node is suitable to run the required CPU model / required features: %v", requiredNodeLabels)
		c.recorder.Event(vmi, k8sv1.EventTypeWarning, controller.NoSuitableNodesForHostModelMigration, warningMsg)
		log.Log.Object(vmi).Warning(warningMsg)
	}
}

func getNodeSelectorsFromVMIMigrationSourceState(sourceState *virtv1.VirtualMachineInstanceMigrationSourceState) (map[string]string, error) {
	result, nodeSelectorKeyForHostModel, err := getHostCpuModelFromMap(sourceState.NodeSelectors)
	if err != nil {
		return nil, err
	}
	log.Log.V(3).Infof("cpu model label selector (\"%s\") defined for migration target pod", nodeSelectorKeyForHostModel)

	return result, nil
}

func prepareNodeSelectorForHostCpuModel(node *k8sv1.Node, pod *k8sv1.Pod, sourcePodNodeSelector map[string]string) (map[string]string, error) {
	result := make(map[string]string)

	migratedAtLeastOnce := false
	// if the vmi already migrated before it should include node selector that consider CPUModelLabel
	for key, value := range sourcePodNodeSelector {
		if strings.Contains(key, virtv1.CPUFeatureLabel) || strings.Contains(key, virtv1.SupportedHostModelMigrationCPU) {
			result[key] = value
			migratedAtLeastOnce = true
		}
	}

	if !migratedAtLeastOnce {
		// only copy node label keys when the VM has not migrated before. Otherwise if we migrate again
		// we could be adding labels we don't want which could prevent migrating back to the original node.
		hostCpuModelMap, nodeSelectorKeyForHostModel, err := getHostCpuModelFromMap(node.Labels)
		if err != nil {
			return nil, err
		}
		maps.Copy(result, hostCpuModelMap)
		log.Log.Object(pod).V(5).Infof("cpu model label selector (\"%s\") defined for migration target pod", nodeSelectorKeyForHostModel)
	}

	return result, nil
}

func getHostCpuModelFromMap(selectorMap map[string]string) (map[string]string, string, error) {
	result := make(map[string]string)
	var hostCpuModel, nodeSelectorKeyForHostModel, hostModelLabelValue string

	for key, value := range selectorMap {
		if after, ok := strings.CutPrefix(key, virtv1.HostModelCPULabel); ok {
			hostCpuModel = after
			hostModelLabelValue = value
		}

		if after, ok := strings.CutPrefix(key, virtv1.HostModelRequiredFeaturesLabel); ok {
			requiredFeature := after
			result[virtv1.CPUFeatureLabel+requiredFeature] = value
		}
	}

	if hostCpuModel == "" {
		return nil, "", fmt.Errorf("unable to locate host cpu model, does not contain label \"%s\" with information", virtv1.HostModelCPULabel)
	}

	nodeSelectorKeyForHostModel = virtv1.SupportedHostModelMigrationCPU + hostCpuModel
	result[nodeSelectorKeyForHostModel] = hostModelLabelValue

	return result, nodeSelectorKeyForHostModel, nil
}

func isNodeSuitableForHostModelMigration(node *k8sv1.Node, requiredNodeLabels map[string]string) bool {
	for key, value := range requiredNodeLabels {
		nodeValue, ok := node.Labels[key]

		if !ok || nodeValue != value {
			return false
		}
	}

	return true
}

func getCPUVendorLabelKey(labels map[string]string) string {
	for key := range labels {
		if strings.HasPrefix(key, virtv1.CPUModelVendorLabel) {
			return key
		}
	}
	return ""
}

func (c *Controller) resolveMigrationConfig(vmi *virtv1.VirtualMachineInstance) (*virtv1.VMIMConfigurationOptions, *v1alpha1.MigrationPolicy, error) {
	vmiNamespace, err := c.clientset.CoreV1().Namespaces().Get(context.Background(), vmi.Namespace, v1.GetOptions{})
	if err != nil {
		return nil, nil, err
	}

	// Initialize using the base defaults from KubeVirt CR
	resolvedConfig := migrationsutil.ToVMIMConfigurationOptions(c.clusterConfig.GetMigrationConfiguration())

	// Fetch cluster policies
	var policies []v1alpha1.MigrationPolicy
	migrationInterfaceList := c.migrationPolicyStore.List()
	for _, obj := range migrationInterfaceList {
		policy := obj.(*v1alpha1.MigrationPolicy)
		policies = append(policies, *policy)
	}
	policiesListObj := v1alpha1.MigrationPolicyList{Items: policies}

	// Override cluster-wide migration configuration if migration policy is matched
	matchedPolicy := matchPolicy(&policiesListObj, vmi, vmiNamespace)

	if matchedPolicy == nil {
		return resolvedConfig, nil, nil
	}

	return applyMigrationPolicySpec(resolvedConfig, &matchedPolicy.Spec), matchedPolicy, nil
}

func (c *Controller) matchMigrationPolicy(vmi *virtv1.VirtualMachineInstance) error {
	resolvedConfig, matchedPolicy, err := c.resolveMigrationConfig(vmi)
	if err != nil {
		return err
	}

	if matchedPolicy != nil {
		vmi.Status.MigrationState.MigrationPolicyName = &matchedPolicy.Name
		log.Log.Object(vmi).Infof("migration is updated by migration policy named %s.", matchedPolicy.Name)
	} else {
		log.Log.Object(vmi).V(3).Infof("no vm migration policy matched for VMI %s", vmi.Name)
	}

	vmi.Status.MigrationState.VMIMConfigurationOptions = resolvedConfig

	return nil
}

func (c *Controller) isMigrationHandedOff(migration *virtv1.VirtualMachineInstanceMigration, vmi *virtv1.VirtualMachineInstance) bool {
	if vmi.IsMigrationSynchronized(migration) && vmi.Status.MigrationState.MigrationUID == migration.UID {
		return true
	}

	migrationKey := controller.MigrationKey(migration)

	c.handOffLock.Lock()
	defer c.handOffLock.Unlock()

	_, isHandedOff := c.handOffMap[migrationKey]
	return isHandedOff
}

func (c *Controller) addHandOffKey(migrationKey string) {
	c.handOffLock.Lock()
	defer c.handOffLock.Unlock()

	c.handOffMap[migrationKey] = struct{}{}
}

func (c *Controller) removeHandOffKey(migrationKey string) {
	c.handOffLock.Lock()
	defer c.handOffLock.Unlock()

	delete(c.handOffMap, migrationKey)
}

func getComputeContainer(pod *k8sv1.Pod) *k8sv1.Container {
	for _, container := range pod.Spec.Containers {
		if container.Name == "compute" {
			return &container
		}
	}
	return nil
}

func getTargetPodLimitsCount(pod *k8sv1.Pod) (int64, error) {
	cc := getComputeContainer(pod)
	if cc == nil {
		return 0, fmt.Errorf("Could not find VMI compute container")
	}

	cpuLimit, ok := cc.Resources.Limits[k8sv1.ResourceCPU]
	if !ok {
		return 0, fmt.Errorf("Could not find dedicated CPU limit in VMI compute container")
	}
	return cpuLimit.Value(), nil
}

func getTargetPodMemoryRequests(pod *k8sv1.Pod) (string, error) {
	cc := getComputeContainer(pod)
	if cc == nil {
		return "", fmt.Errorf("Could not find VMI compute container")
	}

	memReq, ok := cc.Resources.Requests[k8sv1.ResourceMemory]
	if !ok {
		return "", fmt.Errorf("Could not find memory request in VMI compute container")
	}

	if hugePagesReq, ok := cc.Resources.Requests[k8sv1.ResourceHugePagesPrefix+"2Mi"]; ok {
		memReq.Add(hugePagesReq)
	}

	if hugePagesReq, ok := cc.Resources.Requests[k8sv1.ResourceHugePagesPrefix+"1Gi"]; ok {
		memReq.Add(hugePagesReq)
	}

	return memReq.String(), nil
}
