package framework

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	k8sv1 "k8s.io/api/core/v1"
	extv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/rand"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/workqueue"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	ctrllog "sigs.k8s.io/controller-runtime/pkg/log"

	v1 "kubevirt.io/api/core/v1"
	"kubevirt.io/client-go/kubecli"

	"kubevirt.io/kubevirt/pkg/apimachinery/patch"
	"kubevirt.io/kubevirt/pkg/controller"
	instancetypevmcontroller "kubevirt.io/kubevirt/pkg/instancetype/controller/vm"
	"kubevirt.io/kubevirt/pkg/testutils"
	virtconfig "kubevirt.io/kubevirt/pkg/virt-config"
	"kubevirt.io/kubevirt/pkg/virt-controller/services"
	"kubevirt.io/kubevirt/pkg/virt-controller/watch/vm"
	"kubevirt.io/kubevirt/pkg/virt-controller/watch/vmi"
	"kubevirt.io/kubevirt/pkg/virt-operator/resource/generate/components"
	"kubevirt.io/kubevirt/tests/framework/matcher"
)

const (
	testNodeName  = "functional-node"
	testNamespace = "kubevirt"

	launcherQemuTimeout = 240
	launcherSubGID      = 107
	controllerWorkers   = 3
	namespaceSuffixLen  = 8
	startupTimeout      = time.Minute
	// Allow time for cold CRD watch caches to initialize on slower CI workers.
	namespaceCleanupTimeout  = time.Minute
	namespaceCleanupInterval = 100 * time.Millisecond

	testNodeCPU     = "8"
	testNodeMemory  = "16Gi"
	testNodeMaxPods = "110"
)

var configureLoggingOnce sync.Once

// Option configures a Framework before startup.
type Option func(*Framework)

// WithKubeVirtConfig configures the VM and VMI controllers before startup.
// A nil configuration leaves the current configuration unchanged.
func WithKubeVirtConfig(config *v1.KubeVirtConfiguration) Option {
	return func(f *Framework) {
		if config == nil {
			return
		}
		f.kvConfig = config.DeepCopy()
	}
}

// WithKubeVirtAnnotations sets annotations on the fake KubeVirt configuration
// consumed by admission and controllers. It does not create a KubeVirt API object.
func WithKubeVirtAnnotations(annotations map[string]string) Option {
	return func(f *Framework) { f.kvAnnotations = maps.Clone(annotations) }
}

// UpdateKubeVirtConfig updates the fake configuration consumed by the production
// handlers and controllers. It does not run virt-operator reconciliation.
func (f *Framework) UpdateKubeVirtConfig(config *v1.KubeVirtConfiguration) {
	GinkgoHelper()
	Expect(f.kvConfigStore).NotTo(BeNil(), "framework must be started before updating configuration")
	Expect(config).NotTo(BeNil())
	kv := testutils.GetFakeKubeVirtClusterConfig(f.kvConfigStore).DeepCopy()
	kv.Spec.Configuration = *config.DeepCopy()
	testutils.UpdateFakeKubeVirtClusterConfig(f.kvConfigStore, kv)
}

type Framework struct {
	env           *envtest.Environment
	restConfig    *rest.Config
	virtClient    kubecli.KubevirtClient
	k8sClient     kubernetes.Interface
	dynamicClient dynamic.Interface

	vmController  *vm.Controller
	vmiController *vmi.Controller

	podSimulator            *PodSimulator
	kvConfig                *v1.KubeVirtConfiguration
	webhooksEnabled         bool
	vmiWebhooksEnabled      bool
	templateWebhooksEnabled bool
	vmStatusWebhookEnabled  bool
	kvAnnotations           map[string]string
	kvConfigStore           cache.Store
	webhookServer           *http.Server
	webhookDone             chan struct{}

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

func New(opts ...Option) *Framework {
	GinkgoHelper()
	configureLoggingOnce.Do(func() {
		// Envtest uses this logger for control plane startup and CRD installation diagnostics.
		ctrllog.SetLogger(GinkgoLogr)
	})
	crds, err := loadCRDs()
	Expect(err).NotTo(HaveOccurred(), "failed to load CRDs")
	f := &Framework{
		env: &envtest.Environment{
			CRDs:               crds,
			UseExistingCluster: new(bool),
		},
		kvConfig:        &v1.KubeVirtConfiguration{},
		webhooksEnabled: true,
	}
	for _, opt := range opts {
		opt(f)
	}
	if f.webhooksEnabled {
		f.configureWebhooks()
	}
	return f
}

func (f *Framework) Start(ctx context.Context) {
	GinkgoHelper()
	f.ctx, f.cancel = context.WithCancel(ctx)
	DeferCleanup(f.Stop)

	cfg, err := f.env.Start()
	Expect(err).NotTo(HaveOccurred(), "failed to start envtest")

	f.initClients(cfg)
	f.restConfig = rest.CopyConfig(cfg)
	// Startup must be bounded even when the shared framework has a background
	// lifetime context. Canceling startup must not stop the running controllers.
	startupCtx, cancelStartup := context.WithTimeout(f.ctx, startupTimeout)
	defer cancelStartup()
	f.createSeedData(startupCtx)

	factory := controller.NewKubeInformerFactory(f.virtClient.RestClient(), f.virtClient, f.k8sClient, nil, testNamespace)

	clusterConfig, _, configStore := testutils.NewFakeClusterConfigUsingKVConfig(f.kvConfig)
	f.kvConfigStore = configStore
	if len(f.kvAnnotations) > 0 {
		kv := testutils.GetFakeKubeVirtClusterConfig(configStore).DeepCopy()
		kv.Annotations = maps.Clone(f.kvAnnotations)
		testutils.UpdateFakeKubeVirtClusterConfig(configStore, kv)
	}
	// A nil Events channel discards events, including during controller shutdown.
	recorder := new(record.FakeRecorder)

	f.vmiController = buildVMIController(f.virtClient, factory, clusterConfig, recorder)
	f.vmController = buildVMController(f.virtClient, factory, clusterConfig, recorder)
	f.podSimulator = NewPodSimulator(f.k8sClient, factory.KubeVirtPod(), testNodeName)

	var syncs []cache.InformerSynced
	// Factory.Start does not expose a shutdown wait. Track the informer goroutines
	// here so Stop can join them before stopping the API server.
	for _, informer := range frameworkInformers(factory) {
		syncs = append(syncs, informer.HasSynced)
		f.wg.Go(func() { informer.RunWithContext(f.ctx) })
	}
	Expect(cache.WaitForCacheSync(startupCtx.Done(), syncs...)).To(BeTrue(), "failed to sync informer caches")

	if f.webhooksEnabled {
		f.startWebhookServer(clusterConfig, factory)
		f.waitForWebhookAdmission()
	}

	f.wg.Go(func() { f.vmiController.Run(controllerWorkers, f.ctx.Done()) })
	f.wg.Go(func() { f.vmController.Run(controllerWorkers, f.ctx.Done()) })
	f.podSimulator.Start(f.ctx)
}

func (f *Framework) Stop() {
	GinkgoHelper()
	if f.cancel != nil {
		f.cancel()
	}
	if f.podSimulator != nil {
		f.podSimulator.Stop()
	}
	f.wg.Wait()
	var webhookErr, envErr error
	if f.webhookServer != nil {
		webhookErr = f.stopWebhookServer()
	}
	if f.env != nil {
		envErr = f.env.Stop()
	}
	Expect(errors.Join(webhookErr, envErr)).NotTo(HaveOccurred(), "failed to stop integration framework")
}

func (f *Framework) VirtClient() kubecli.KubevirtClient {
	return f.virtClient
}

func (f *Framework) K8sClient() kubernetes.Interface {
	return f.k8sClient
}

// RESTConfig returns a copy for constructing additional clients after Start.
func (f *Framework) RESTConfig() *rest.Config {
	return rest.CopyConfig(f.restConfig)
}

func (f *Framework) CreateNamespace(ctx context.Context) string {
	GinkgoHelper()
	ns := fmt.Sprintf("test-%s", rand.String(namespaceSuffixLen))
	_, err := f.virtClient.CoreV1().Namespaces().Create(ctx, &k8sv1.Namespace{
		Name: ns,
	}, metav1.CreateOptions{})
	Expect(err).NotTo(HaveOccurred(), fmt.Sprintf("failed to create namespace %s", ns))
	DeferCleanup(func(ctx SpecContext) {
		Expect(f.cleanupNamespace(ns)).To(Succeed())
		_, err := f.virtClient.CoreV1().Namespaces().Get(ctx, ns, metav1.GetOptions{})
		Expect(err).To(MatchError(k8serrors.IsNotFound, "IsNotFound"))
		vms, err := f.virtClient.VirtualMachine(ns).List(ctx, metav1.ListOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(vms.Items).To(BeEmpty())
		vmis, err := f.virtClient.VirtualMachineInstance(ns).List(ctx, metav1.ListOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(vmis.Items).To(BeEmpty())
		pods, err := f.virtClient.CoreV1().Pods(ns).List(ctx, metav1.ListOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(pods.Items).To(BeEmpty())
	})
	return ns
}

// envtest has no namespace or garbage collection controllers. Delete all
// namespaced resources and clear their finalizers before finalizing the namespace.
func (f *Framework) cleanupNamespace(ns string) error {
	ctx, cancel := context.WithTimeout(f.ctx, namespaceCleanupTimeout)
	defer cancel()
	if err := f.virtClient.CoreV1().Namespaces().Delete(ctx, ns, metav1.DeleteOptions{}); err != nil && !k8serrors.IsNotFound(err) {
		return fmt.Errorf("deleting namespace %s: %w", ns, err)
	}
	resources, err := f.k8sClient.Discovery().ServerPreferredNamespacedResources()
	if err != nil {
		return fmt.Errorf("discovering namespaced resources: %w", err)
	}
	err = wait.PollUntilContextCancel(ctx, namespaceCleanupInterval, true, func(ctx context.Context) (bool, error) {
		return cleanupResources(ctx, f.dynamicClient, resources, ns)
	})
	if err != nil {
		return fmt.Errorf("cleaning resources in namespace %s: %w", ns, err)
	}
	nsObj, err := f.virtClient.CoreV1().Namespaces().Get(ctx, ns, metav1.GetOptions{})
	if k8serrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("getting namespace %s after deletion: %w", ns, err)
	}
	nsObj.Spec.Finalizers = nil
	if _, err = f.virtClient.CoreV1().Namespaces().Finalize(ctx, nsObj, metav1.UpdateOptions{}); err != nil && !k8serrors.IsNotFound(err) {
		return fmt.Errorf("finalizing namespace %s: %w", ns, err)
	}
	return nil
}

func cleanupResources(ctx context.Context, client dynamic.Interface, resources []*metav1.APIResourceList, ns string) (bool, error) {
	empty := true
	for _, resourceList := range resources {
		gv, err := schema.ParseGroupVersion(resourceList.GroupVersion)
		if err != nil {
			return false, err
		}
		for _, resource := range resourceList.APIResources {
			if !resource.Namespaced || !slices.Contains(resource.Verbs, "list") || !slices.Contains(resource.Verbs, "delete") {
				continue
			}
			resourceEmpty, cleanupErr := cleanupResource(ctx, client.Resource(gv.WithResource(resource.Name)).Namespace(ns))
			if cleanupErr != nil {
				return false, cleanupErr
			}
			empty = empty && resourceEmpty
		}
	}
	return empty, nil
}

func cleanupResource(ctx context.Context, api dynamic.ResourceInterface) (bool, error) {
	objects, err := api.List(ctx, metav1.ListOptions{})
	if err != nil {
		return false, err
	}
	for _, object := range objects.Items {
		err = api.Delete(ctx, object.GetName(), metav1.DeleteOptions{GracePeriodSeconds: new(int64)})
		if err != nil && !k8serrors.IsNotFound(err) {
			return false, err
		}
		if len(object.GetFinalizers()) > 0 {
			payload, err := patch.New(patch.WithAdd("/metadata/finalizers", nil)).GeneratePayload()
			if err != nil {
				return false, err
			}
			_, err = api.Patch(ctx, object.GetName(), types.JSONPatchType, payload, metav1.PatchOptions{})
			if err != nil && !k8serrors.IsNotFound(err) {
				return false, err
			}
		}
	}
	return len(objects.Items) == 0, nil
}

func (f *Framework) initClients(cfg *rest.Config) {
	GinkgoHelper()
	var err error
	f.virtClient, err = kubecli.GetKubevirtClientFromRESTConfig(cfg)
	Expect(err).NotTo(HaveOccurred(), "failed to create kubevirt client")
	f.k8sClient, err = kubecli.GetK8sClientFromRESTConfig(cfg)
	Expect(err).NotTo(HaveOccurred(), "failed to create k8s client")
	f.dynamicClient, err = dynamic.NewForConfig(cfg)
	Expect(err).NotTo(HaveOccurred(), "failed to create dynamic client")
	matcher.SetClient(func() kubecli.KubevirtClient { return f.virtClient })
}

func frameworkInformers(factory controller.KubeInformerFactory) []cache.SharedIndexInformer {
	return []cache.SharedIndexInformer{
		factory.VMI(),
		factory.VirtualMachinePreset(),
		factory.VirtualMachine(),
		factory.KubeVirtPod(),
		factory.PersistentVolumeClaim(),
		factory.VirtualMachineInstanceMigration(),
		factory.StorageClass(),
		factory.Namespace(),
		factory.ControllerRevision(),
		factory.KubeVirt(),
		factory.ResourceQuota(),
		factory.DummyDataVolume(),
		factory.DummyDataSource(),
		factory.DummyStorageProfile(),
		factory.DummyCDI(),
		factory.DummyCDIConfig(),
	}
}

func buildVMIController(
	virtClient kubecli.KubevirtClient,
	factory controller.KubeInformerFactory,
	clusterConfig *virtconfig.ClusterConfig,
	recorder record.EventRecorder,
) *vmi.Controller {
	GinkgoHelper()
	templateService := services.NewTemplateService(
		"virt-launcher:latest",
		launcherQemuTimeout,
		"/var/run/kubevirt",
		"/var/run/kubevirt-ephemeral-disks",
		"/container-disks",
		"/hotplug-disks",
		"",
		factory.PersistentVolumeClaim().GetStore(),
		virtClient,
		clusterConfig,
		launcherSubGID,
		"virt-exportserver:latest",
		factory.ResourceQuota().GetStore(),
		factory.Namespace().GetStore(),
	)
	queue := workqueue.NewTypedRateLimitingQueueWithConfig(
		workqueue.DefaultTypedControllerRateLimiter[string](),
		workqueue.TypedRateLimitingQueueConfig[string]{Name: "envtest-vmi"},
	)
	ctrl, err := vmi.NewController(vmi.ControllerConfig{
		Queue:           queue,
		Client:          virtClient,
		Recorder:        recorder,
		ClusterConfig:   clusterConfig,
		TemplateService: templateService,
		Informers: vmi.Informers{
			VMI:            factory.VMI(),
			VM:             factory.VirtualMachine(),
			Pod:            factory.KubeVirtPod(),
			PVC:            factory.PersistentVolumeClaim(),
			Migration:      factory.VirtualMachineInstanceMigration(),
			StorageClass:   factory.StorageClass(),
			DataVolume:     factory.DummyDataVolume(),
			StorageProfile: factory.DummyStorageProfile(),
			CDI:            factory.DummyCDI(),
			CDIConfig:      factory.DummyCDIConfig(),
			KubeVirt:       factory.KubeVirt(),
		},
		Network: vmi.NetworkDependencies{
			AnnotationsGenerator: &noopAnnotationsGenerator{},
			StatusUpdater:        stubNetVMIStatusUpdater{},
			SpecValidator:        noopSpecValidator,
			MigrationEvaluator:   &noopMigrationEvaluator{},
		},
		StorageAnnotationsGenerator: &noopStorageAnnotationsGenerator{},
		TopologyHinter:              &noopTopologyHinter{},
		VsockAllocator:              &noopVsockAllocator{},
	})
	Expect(err).NotTo(HaveOccurred(), "failed to create VMI controller")
	return ctrl
}

func buildVMController(
	virtClient kubecli.KubevirtClient,
	factory controller.KubeInformerFactory,
	clusterConfig *virtconfig.ClusterConfig,
	recorder record.EventRecorder,
) *vm.Controller {
	GinkgoHelper()
	queue := workqueue.NewTypedRateLimitingQueueWithConfig(
		workqueue.DefaultTypedControllerRateLimiter[string](),
		workqueue.TypedRateLimitingQueueConfig[string]{Name: "envtest-vm"},
	)
	ctrl, err := vm.NewController(
		queue,
		factory.VMI(),
		factory.VirtualMachine(),
		factory.DummyDataVolume(),
		factory.DummyDataSource(),
		factory.KubeVirt(),
		factory.Namespace(),
		factory.PersistentVolumeClaim(),
		factory.ControllerRevision(),
		recorder,
		virtClient,
		clusterConfig,
		&noopSynchronizer{},
		instancetypevmcontroller.NewControllerStub(),
		nil,
		nil,
	)
	Expect(err).NotTo(HaveOccurred(), "failed to create VM controller")
	return ctrl
}

func (f *Framework) createSeedData(ctx context.Context) {
	GinkgoHelper()
	for _, ns := range []string{"default", testNamespace} {
		_, err := f.virtClient.CoreV1().Namespaces().Create(ctx, &k8sv1.Namespace{
			Name: ns,
		}, metav1.CreateOptions{})
		if err != nil && !k8serrors.IsAlreadyExists(err) {
			Expect(err).NotTo(HaveOccurred(), fmt.Sprintf("failed to create namespace %s", ns))
		}
	}

	_, err := f.virtClient.CoreV1().Nodes().Create(ctx, &k8sv1.Node{
		Name: testNodeName,
		Status: k8sv1.NodeStatus{
			Conditions: []k8sv1.NodeCondition{
				{
					Type:   k8sv1.NodeReady,
					Status: k8sv1.ConditionTrue,
				},
			},
			Allocatable: k8sv1.ResourceList{
				k8sv1.ResourceCPU:    resource.MustParse(testNodeCPU),
				k8sv1.ResourceMemory: resource.MustParse(testNodeMemory),
				k8sv1.ResourcePods:   resource.MustParse(testNodeMaxPods),
			},
		},
	}, metav1.CreateOptions{})
	Expect(err).NotTo(HaveOccurred(), "failed to create node")
}

func loadCRDs() ([]*extv1.CustomResourceDefinition, error) {
	crds, err := components.NewInstallStrategyCRDs()
	if err != nil {
		return nil, fmt.Errorf("failed to generate CRDs: %w", err)
	}

	// The install strategy excludes the KubeVirt CRD, which envtest also needs.
	kubeVirtCRD, err := components.NewKubeVirtCrd()
	if err != nil {
		return nil, fmt.Errorf("failed to generate KubeVirt CRD: %w", err)
	}
	return append(crds, kubeVirtCRD), nil
}
