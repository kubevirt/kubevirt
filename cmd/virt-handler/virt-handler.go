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
 * Copyright 2017 Red Hat, Inc.
 *
 */

package main

import (
	"context"
	"crypto/tls"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/emicklei/go-restful/v3"
	flag "github.com/spf13/pflag"
	"golang.org/x/time/rate"
	k8sv1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/fields"
	"libvirt.org/go/libvirtxml"

	"kubevirt.io/kubevirt/pkg/checkpoint"
	netresources "kubevirt.io/kubevirt/pkg/network/resources"
	"kubevirt.io/kubevirt/pkg/virt-handler/ksm"
	notifymanager "kubevirt.io/kubevirt/pkg/virt-handler/notify-manager"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	k8coresv1 "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/certificate"
	"k8s.io/client-go/util/flowcontrol"
	"k8s.io/client-go/util/workqueue"

	"kubevirt.io/kubevirt/pkg/safepath"

	"kubevirt.io/kubevirt/pkg/util/ratelimiter"

	scraper "kubevirt.io/kubevirt/pkg/downwardmetrics/scraper"

	"kubevirt.io/kubevirt/pkg/healthz"

	v1 "kubevirt.io/api/core/v1"
	"kubevirt.io/client-go/kubecli"
	"kubevirt.io/client-go/log"
	clientutil "kubevirt.io/client-go/util"

	virtwait "kubevirt.io/kubevirt/pkg/apimachinery/wait"
	"kubevirt.io/kubevirt/pkg/certificates/bootstrap"
	"kubevirt.io/kubevirt/pkg/controller"
	clientmetrics "kubevirt.io/kubevirt/pkg/monitoring/metrics/common/client"
	metrics "kubevirt.io/kubevirt/pkg/monitoring/metrics/virt-handler"
	"kubevirt.io/kubevirt/pkg/monitoring/metrics/virt-handler/collector"
	metricshandler "kubevirt.io/kubevirt/pkg/monitoring/metrics/virt-handler/handler"
	"kubevirt.io/kubevirt/pkg/monitoring/metrics/virt-handler/vmstats"
	"kubevirt.io/kubevirt/pkg/monitoring/profiler"
	"kubevirt.io/kubevirt/pkg/network/passt"
	netsetup "kubevirt.io/kubevirt/pkg/network/setup"
	"kubevirt.io/kubevirt/pkg/service"
	containerdisk "kubevirt.io/kubevirt/pkg/storage/container-disk"
	"kubevirt.io/kubevirt/pkg/util"
	kvtls "kubevirt.io/kubevirt/pkg/util/tls"
	virtconfig "kubevirt.io/kubevirt/pkg/virt-config"
	virthandler "kubevirt.io/kubevirt/pkg/virt-handler"
	virtcache "kubevirt.io/kubevirt/pkg/virt-handler/cache"
	cmdclient "kubevirt.io/kubevirt/pkg/virt-handler/cmd-client"
	hcontainerdisk "kubevirt.io/kubevirt/pkg/virt-handler/container-disk"
	dmetricsmanager "kubevirt.io/kubevirt/pkg/virt-handler/dmetrics-manager"
	hotplugvolume "kubevirt.io/kubevirt/pkg/virt-handler/hotplug-disk"
	"kubevirt.io/kubevirt/pkg/virt-handler/isolation"
	launcherclients "kubevirt.io/kubevirt/pkg/virt-handler/launcher-clients"
	migrationproxy "kubevirt.io/kubevirt/pkg/virt-handler/migration-proxy"
	nodelabeller "kubevirt.io/kubevirt/pkg/virt-handler/node-labeller"
	virthandlerplugins "kubevirt.io/kubevirt/pkg/virt-handler/plugins"
	"kubevirt.io/kubevirt/pkg/virt-handler/rest"
	"kubevirt.io/kubevirt/pkg/virt-handler/seccomp"
	"kubevirt.io/kubevirt/pkg/virt-handler/selinux"
	"kubevirt.io/kubevirt/pkg/virt-handler/vsock"
	vsockmode "kubevirt.io/kubevirt/pkg/vsock/mode"
	"kubevirt.io/kubevirt/pkg/vsock/server"
)

const (
	defaultWatchdogTimeout = 30 * time.Second

	// Default port that virt-handler listens on.
	defaultPort = 8185

	// Default address that virt-handler listens on.
	defaultHost = "0.0.0.0"

	hostOverride = ""

	podIpAddress = ""

	// This value reflects in the max number of VMIs per node
	maxDevices = 1000

	maxRequestsInFlight = 3
	// Default port that virt-handler listens to console requests
	defaultConsoleServerPort = 8186

	// Default port that virt-handler listens for vmstats requests
	defaultVMStatsServerPort = 8187

	// Default period for resyncing virt-launcher domain cache
	defaultDomainResyncPeriodSeconds = 300

	// Default seconds to wait for migration connections to terminate before shutting down
	defaultGracefulShutdownSeconds = 300

	// Default ConfigMap name of CA
	defaultCAConfigMapName = "kubevirt-ca"

	// Default certificate and key paths
	defaultVsockClientCertFilePath = "/etc/virt-handler/vsockclientcertificates/tls.crt"
	defaultVsockClientKeyFilePath  = "/etc/virt-handler/vsockclientcertificates/tls.key"
	defaultTlsCertFilePath         = "/etc/virt-handler/servercertificates/tls.crt"
	defaultTlsKeyFilePath          = "/etc/virt-handler/servercertificates/tls.key"
	defaultMigrationCertFilePath   = "/etc/virt-handler/migrationservercertificates/tls.crt"
	defaultMigrationKeyFilePath    = "/etc/virt-handler/migrationservercertificates/tls.key"
)

var (
	defaultCNTypes = []string{"virt-handler", "migration"}
)

type virtHandlerApp struct {
	service.ServiceListen
	HostOverride              string
	PodIpAddress              string
	VirtShareDir              string
	VirtPrivateDir            string
	KubeletPodsDir            string
	KubeletRoot               string
	WatchdogTimeoutDuration   time.Duration
	MaxDevices                int
	MaxRequestsInFlight       int
	domainResyncPeriodSeconds int
	gracefulShutdownSeconds   int
	migrationCNTypes          []string

	caConfigMapName         string
	vsockClientCertFilePath string
	vsockClientKeyFilePath  string
	serverCertFilePath      string
	serverKeyFilePath       string
	migrationCertFilePath   string
	migrationKeyFilePath    string
	externallyManaged       bool

	virtClient kubecli.KubevirtClient
	k8sClient  kubernetes.Interface
	namespace  string

	migrationServerTLSConfig *tls.Config
	serverTLSConfig          *tls.Config
	migrationClientTLSConfig *tls.Config
	vmStatsTLSConfig         *tls.Config
	consoleServerPort        int
	vmStatsServerPort        int
	vsockClientCertManager   certificate.Manager
	servercertmanager        certificate.Manager
	migrationCertManager     certificate.Manager
	promTLSConfig            *tls.Config
	clusterConfig            *virtconfig.ClusterConfig
	reloadableRateLimiter    *ratelimiter.ReloadableRateLimiter
	caManager                kvtls.ClientCAManager
	enableNodeLabeller       bool
}

var (
	_                service.Service = &virtHandlerApp{}
	apiHealthVersion                 = new(healthz.KubeApiHealthzVersion)
)

func (app *virtHandlerApp) prepareCertManager() (err error) {
	app.vsockClientCertManager = bootstrap.NewFileCertificateManager(app.vsockClientCertFilePath, app.vsockClientKeyFilePath)
	app.servercertmanager = bootstrap.NewFileCertificateManager(app.serverCertFilePath, app.serverKeyFilePath)
	app.migrationCertManager = bootstrap.NewFileCertificateManager(app.migrationCertFilePath, app.migrationKeyFilePath)
	return
}

func (app *virtHandlerApp) markNodeAsUnschedulable(logger *log.FilteredLogger) {
	data := fmt.Appendf(nil, `{"metadata": { "labels": {"%s": "false"}}}`, v1.NodeSchedulable)
	_, err := app.k8sClient.CoreV1().Nodes().Patch(context.Background(), app.HostOverride, types.StrategicMergePatchType, data, metav1.PatchOptions{})
	if err != nil {
		logger.Reason(err).Error("Unable to mark node as unschedulable")
	}
}

func (app *virtHandlerApp) Run() {
	// HostOverride should default to os.Hostname(), to make sure we handle errors ensure it here.
	if app.HostOverride == "" {
		defaultHostName, err := os.Hostname()
		if err != nil {
			panic(err)
		}
		app.HostOverride = defaultHostName
	}

	if app.PodIpAddress == "" {
		panic(fmt.Errorf("no pod ip detected"))
	}

	logger := log.Log
	logger.V(1).Infof("hostname %s", app.HostOverride)
	var err error

	app.reloadableRateLimiter = ratelimiter.NewReloadableRateLimiter(flowcontrol.NewTokenBucketRateLimiter(virtconfig.DefaultVirtHandlerQPS, virtconfig.DefaultVirtHandlerBurst))
	clientmetrics.RegisterRestConfigHooks()
	clientConfig, err := kubecli.GetKubevirtClientConfig()
	if err != nil {
		panic(err)
	}
	clientConfig.RateLimiter = app.reloadableRateLimiter
	app.virtClient, err = kubecli.GetKubevirtClientFromRESTConfig(clientConfig)
	if err != nil {
		panic(err)
	}
	app.k8sClient, err = kubecli.GetK8sClientFromRESTConfig(clientConfig)
	if err != nil {
		panic(err)
	}

	app.markNodeAsUnschedulable(logger)

	app.namespace, err = clientutil.GetNamespace()
	if err != nil {
		logger.Criticalf("Error searching for namespace: %v", err)
		os.Exit(2)
	}

	go func() {
		sigint := make(chan os.Signal, 1)

		signal.Notify(sigint, syscall.SIGTERM)

		<-sigint

		app.markNodeAsUnschedulable(logger)
		os.Exit(0)
	}()

	// Create event recorder
	broadcaster := record.NewBroadcaster()
	broadcaster.StartRecordingToSink(&k8coresv1.EventSinkImpl{Interface: app.k8sClient.CoreV1().Events(k8sv1.NamespaceAll)})
	// Scheme is used to create an ObjectReference from an Object (e.g. VirtualMachineInstance) during Event creation
	recorder := broadcaster.NewRecorder(scheme.Scheme, k8sv1.EventSource{Component: "virt-handler", Host: app.HostOverride})

	// Wire VirtualMachineInstance controller
	factory := controller.NewKubeInformerFactory(app.virtClient.RestClient(), app.virtClient, app.k8sClient, nil, app.namespace)

	vmiInformer := factory.VMI()
	vmiSourceInformer := factory.VMISourceHost(app.HostOverride)
	vmiTargetInformer := factory.VMITargetHost(app.HostOverride)
	pluginInformer := factory.Plugin()
	// Registered here, before factory.Start, because the feature gate is
	// read from this informer's store once it has synced. Requesting it
	// after Start would hand back an informer nothing ever runs.
	kubeVirtInformer := factory.KubeVirt()

	checkpointPath := filepath.Join(app.VirtPrivateDir, "ghost-records")
	checkpointPathTmp := filepath.Join(app.VirtPrivateDir, "ghost-records-temp")
	err = util.MkdirAllWithNosec(checkpointPath)
	if err != nil {
		panic(err)
	}

	err = util.MkdirAllWithNosec(checkpointPathTmp)
	if err != nil {
		panic(err)
	}
	// We keep a record on disk of every launcher virt-handler adopts. It is
	// the default source the domain informer discovers from, and with the
	// gate on it is also the half of the union that still knows about a
	// launcher whose VMI has left the cluster.
	ghostRecordStore := virtcache.InitializeGhostRecordCache(virtcache.NewIterableCheckpointManager(checkpointPath, checkpointPathTmp))

	cmdclient.SetPodsBaseDir("/pods")
	containerdisk.SetKubeletPodsDirectory(app.KubeletPodsDir)

	if err := app.prepareCertManager(); err != nil {
		logger.Criticalf("Error preparing the certificate manager: %v", err)
		os.Exit(2)
	}

	podIsolationDetector := isolation.NewSocketBasedIsolationDetector()
	app.clusterConfig, err = virtconfig.NewClusterConfig(factory.CRD(), kubeVirtInformer, app.namespace)
	if err != nil {
		panic(err)
	}
	// set log verbosity
	app.clusterConfig.SetConfigModifiedCallback(app.shouldChangeLogVerbosity)
	app.clusterConfig.SetConfigModifiedCallback(app.shouldChangeRateLimiter)
	app.clusterConfig.SetConfigModifiedCallback(app.installKubevirtSeccompProfile)

	if err := app.setupTLS(factory); err != nil {
		logger.Criticalf("Error constructing migration tls config: %v", err)
		os.Exit(2)
	}
	vsockMgr := server.NewVSOCKHypervisorService(1, app.caManager)

	vsockConfigCallback := func() {
		if app.clusterConfig.VSOCKEnabled() {
			logger.Infof("VSOCK child namespace mode: %s", vsockmode.VsockChildNsMode(vsockmode.DefaultProcPath))
			vsockMgr.Start()
		} else {
			vsockMgr.Stop()
		}
	}

	app.clusterConfig.SetConfigModifiedCallback(vsockConfigCallback)

	migrationProxy := migrationproxy.NewMigrationProxyManager(app.migrationServerTLSConfig, app.migrationClientTLSConfig, app.clusterConfig)

	stop := make(chan struct{})
	defer close(stop)

	// Create a ListWatch filtered to only the local node
	listWatch := cache.NewListWatchFromClient(
		app.k8sClient.CoreV1().RESTClient(),
		"nodes",
		metav1.NamespaceAll,
		fields.OneTermEqualSelector("metadata.name", app.HostOverride),
	)

	nodeInformer := cache.NewSharedInformer(listWatch, &k8sv1.Node{}, controller.ResyncPeriod(12*time.Hour))

	ksmHandler := ksm.NewHandler(app.HostOverride, app.k8sClient.CoreV1(), nodeInformer.GetStore(), app.clusterConfig)

	var capabilities libvirtxml.Caps
	var hostCpuModel string

	hostCapsFile, err := os.ReadFile(filepath.Join(nodelabeller.NodeLabellerVolumePath, "capabilities.xml"))
	if err != nil {
		panic(err)
	}

	if err := capabilities.Unmarshal(string(hostCapsFile)); err != nil {
		panic(err)
	}

	machines := getMachines(capabilities)

	nodeLabellerrecorder := broadcaster.NewRecorder(scheme.Scheme, k8sv1.EventSource{Component: "node-labeller", Host: app.HostOverride})
	nodeLabellerController, err := nodelabeller.NewNodeLabeller(app.clusterConfig,
		app.k8sClient.CoreV1().Nodes(),
		nodeInformer.GetStore(),
		app.HostOverride,
		nodeLabellerrecorder,
		capabilities.Host.CPU.Counter,
		machines,
	)
	if err != nil {
		panic(err)
	}

	hostCpuModel = nodeLabellerController.GetHostCpuModel().Name

	if app.enableNodeLabeller {
		go nodeLabellerController.Run(stop)
	}

	downwardMetricsManager := dmetricsmanager.NewDownwardMetricsManager(app.HostOverride)

	notifyManager := notifymanager.NewPipeManager(podIsolationDetector, app.VirtShareDir)
	// launcherClientsManager and the domain informer are built further down,
	// once the KubeVirt informer has synced and the feature gate can be read.

	netConf := netsetup.NewNetConf(app.clusterConfig)
	netStat := netsetup.NewNetStat(app.clusterConfig)
	passtRepairHandler := passt.NewRepairManager()

	// Bootstrapping. From here on the startup order matters

	factory.Start(stop)

	// The feature gate lives in the KubeVirt CR, so it cannot be read until
	// that informer has synced: before then ClusterConfig falls back to the
	// defaults and every gate reads as disabled. Resolve it once here and
	// pass the result down, so the whole process agrees on one value.
	if !cache.WaitForCacheSync(stop, kubeVirtInformer.HasSynced) {
		logger.Criticalf("failed to sync the KubeVirt informer")
		return
	}
	vmiDiscovery := app.clusterConfig.VMIBasedLauncherDiscoveryEnabled()
	// Logged unconditionally, including when disabled: an enabled gate that
	// virt-handler failed to observe is otherwise indistinguishable from one
	// that was never set.
	logger.Infof("VMI-based launcher discovery enabled: %t", vmiDiscovery)

	launcherClientsManager := launcherclients.NewLauncherClientsManager(podIsolationDetector, notifyManager, ghostRecordStore)
	domainSharedInformer := virtcache.NewSharedInformer(app.VirtShareDir, int(app.WatchdogTimeoutDuration.Seconds()), recorder, vmiInformer.GetStore(), time.Duration(app.domainResyncPeriodSeconds)*time.Second, ghostRecordStore, vmiDiscovery)

	if vmiDiscovery {
		// Half of discovery reads the VMI store, so an early List would
		// see only the ghost record half and sync an incomplete domain
		// cache: exactly the launchers this gate exists to find would be
		// missing from it until the first resync.
		logger.Info("VMIBasedLauncherDiscovery enabled: waiting for VMI informer sync before domain list")
		if !cache.WaitForCacheSync(stop, vmiInformer.HasSynced) {
			logger.Criticalf("failed to sync VMI informer before starting the domain informer")
			return
		}
	}
	go domainSharedInformer.Run(stop)
	go nodeInformer.Run(stop)
	cache.WaitForCacheSync(
		stop,
		vmiInformer.HasSynced,
		vmiSourceInformer.HasSynced,
		vmiTargetInformer.HasSynced,
		domainSharedInformer.HasSynced,
		factory.CRD().HasSynced,
		kubeVirtInformer.HasSynced,
		nodeInformer.HasSynced,
		pluginInformer.HasSynced,
	)

	nodeHookManager, err := virthandlerplugins.NewNodeHookManager(pluginInformer.GetStore(), app.clusterConfig)
	if err != nil {
		panic(err)
	}

	// Resolve migration IP after cache sync so GetMigrationConfiguration has the actual KubeVirt CR
	allowFallback := virthandler.IsMigrationNetworkFallbackAllowed(app.clusterConfig.GetMigrationConfiguration())
	migrationIpAddress, err := virthandler.FindMigrationIP(app.PodIpAddress, allowFallback)
	if err != nil {
		panic(err)
	}

	// The VM, migration-source and migration-target controllers share one workqueue
	// and one set of expectations, both owned by the Arbiter. That is what makes it
	// impossible for two of them to act on the same VMI at the same time.
	vmiQueue := workqueue.NewTypedRateLimitingQueueWithConfig(
		workqueue.NewTypedMaxOfRateLimiter(
			workqueue.NewTypedItemExponentialFailureRateLimiter[string](5*time.Millisecond, 1000*time.Second),
			&workqueue.TypedBucketRateLimiter[string]{Limiter: rate.NewLimiter(rate.Limit(30), 300)},
		),
		workqueue.TypedRateLimitingQueueConfig[string]{Name: "virt-handler-vmi"},
	)
	vmiExpectations := controller.NewUIDTrackingControllerExpectations(controller.NewControllerExpectations())

	migrationSourceController, err := virthandler.NewMigrationSourceController(
		recorder,
		app.virtClient,
		app.HostOverride,
		vmiQueue,
		vmiExpectations,
		launcherClientsManager,
		vmiSourceInformer,
		domainSharedInformer,
		app.clusterConfig,
		podIsolationDetector,
		migrationProxy,
		"/proc/%d/root/var/run",
		netStat,
		passtRepairHandler,
		pluginInformer.GetStore(),
		nodeHookManager,
	)
	if err != nil {
		panic(err)
	}

	containerDiskState := filepath.Join(app.VirtPrivateDir, "container-disk-mount-state")
	if err := os.MkdirAll(containerDiskState, 0o700); err != nil {
		panic(err)
	}

	containerDiskStateTmp := filepath.Join(app.VirtPrivateDir, "container-disk-mount-state-temp")
	if err := os.MkdirAll(containerDiskStateTmp, 0700); err != nil {
		panic(err)
	}

	cdMounter := hcontainerdisk.NewMounter(podIsolationDetector,
		checkpoint.NewSimpleCheckpointManager(containerDiskState, containerDiskStateTmp),
		app.clusterConfig,
	)

	hotplugState := filepath.Join(app.VirtPrivateDir, "hotplug-volume-mount-state")
	if err := os.MkdirAll(hotplugState, 0o700); err != nil {
		panic(err)
	}
	hotplugStateTmp := filepath.Join(app.VirtPrivateDir, "hotplug-volume-mount-state-temp")
	if err := os.MkdirAll(hotplugStateTmp, 0o700); err != nil {
		panic(err)
	}

	hvMounter := hotplugvolume.NewVolumeMounter(
		checkpoint.NewSimpleCheckpointManager(hotplugState, hotplugStateTmp),
		app.KubeletPodsDir, app.HostOverride,
	)

	migrationTargetController, err := virthandler.NewMigrationTargetController(
		recorder,
		app.virtClient,
		app.HostOverride,
		migrationIpAddress,
		vmiQueue,
		vmiExpectations,
		launcherClientsManager,
		vmiTargetInformer,
		domainSharedInformer,
		app.clusterConfig,
		podIsolationDetector,
		migrationProxy,
		"/proc/%d/root/var/run",
		&capabilities,
		netConf,
		netStat,
		passtRepairHandler,
		pluginInformer.GetStore(),
		nodeHookManager,
		cdMounter,
		hvMounter,
		netresources.NewMemoryCalculator(app.clusterConfig),
	)
	if err != nil {
		panic(err)
	}

	cbtHandler := virthandler.NewCBTHandler()

	vmController, err := virthandler.NewVirtualMachineController(
		vmiQueue,
		vmiExpectations,
		recorder,
		app.virtClient,
		app.k8sClient,
		nodeInformer.GetStore(),
		app.HostOverride,
		app.KubeletRoot,
		launcherClientsManager,
		vmiSourceInformer,
		vmiInformer.GetStore(),
		domainSharedInformer,
		app.MaxDevices,
		app.clusterConfig,
		podIsolationDetector,
		migrationProxy,
		downwardMetricsManager,
		&capabilities,
		hostCpuModel,
		netConf,
		netStat,
		cbtHandler,
		pluginInformer.GetStore(),
		nodeHookManager,
		cdMounter,
		hvMounter,
	)
	if err != nil {
		panic(err)
	}

	arbiter, err := virthandler.NewArbiter(
		app.HostOverride,
		vmiQueue,
		vmiExpectations,
		vmiSourceInformer,
		vmiTargetInformer,
		domainSharedInformer,
		vmiInformer.GetStore(),
		vmController,
		migrationSourceController,
		migrationTargetController,
	)
	if err != nil {
		panic(err)
	}

	pluginInformer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    func(_ interface{}) { vmController.InvalidatePluginsCache() },
		UpdateFunc: func(_, _ interface{}) { vmController.InvalidatePluginsCache() },
		DeleteFunc: func(_ interface{}) { vmController.InvalidatePluginsCache() },
	})
	pluginInformer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    func(_ interface{}) { migrationTargetController.InvalidatePluginsCache() },
		UpdateFunc: func(_, _ interface{}) { migrationTargetController.InvalidatePluginsCache() },
		DeleteFunc: func(_ interface{}) { migrationTargetController.InvalidatePluginsCache() },
	})

	promErrCh := make(chan error)
	go app.runPrometheusServer(promErrCh)

	vmStatsHandler := vmstats.NewVMStatsHandler(
		vmiSourceInformer.GetStore(),
		app.clusterConfig,
		collector.NewConcurrentCollector(app.MaxRequestsInFlight),
	)
	go app.runVMStatsServer(vmStatsHandler)

	lifecycleHandler := rest.NewLifecycleHandler(
		recorder,
		vmiSourceInformer.GetStore(),
		app.VirtShareDir,
	)

	go app.servercertmanager.Start()
	go app.migrationCertManager.Start()
	go app.vsockClientCertManager.Start()

	se, exists, err := selinux.NewSELinux()
	if err == nil && exists {
		// relabel tun device

		devTun, err := safepath.JoinAndResolveWithRelativeRoot("/", "/dev/net/tun")
		if err != nil {
			panic(err)
		}
		devNull, err := safepath.JoinAndResolveWithRelativeRoot("/", "/dev/null")
		if err != nil {
			panic(err)
		}
		err = selinux.RelabelFilesUnprivileged(se.IsPermissive(), devTun, devNull)
		if err != nil {
			panic(fmt.Errorf("error relabeling required files: %v", err))
		}
	} else if err != nil {
		//an error occurred
		panic(fmt.Errorf("failed to detect the presence of selinux: %v", err))
	}

	if err := metrics.SetupMetrics(app.HostOverride, app.MaxRequestsInFlight, vmiSourceInformer, vmiInformer, domainSharedInformer, machines); err != nil {
		panic(err)
	}

	if err := scraper.RunDownwardMetricsCollector(context.Background(), app.HostOverride, vmiSourceInformer, podIsolationDetector); err != nil {
		panic(fmt.Errorf("failed to set up the downwardMetrics collector: %v", err))
	}

	go vmController.Run(stop)
	// 20 workers = the 10 VM + 5 source + 5 target workers the three per-controller
	// pools used to have, now drawing on one queue. Losing the per-pool isolation is
	// a deliberate trade-off: enough slow syncs (storage hang, launcher stall) can
	// occupy all workers and delay unrelated migration work, but a node whose VMs
	// are stalling en masse is in no shape to finish migrations either, and per-key
	// serialization - the actual correctness fix - is what the single queue buys.
	// Per-role worker budgets inside the Arbiter would restore the isolation at the
	// cost of reintroducing the partitioning this change removes.
	go arbiter.Run(20, stop)
	go ksmHandler.Run(stop)

	doneCh := make(chan string)
	defer close(doneCh)

	consoleHandler := rest.NewConsoleHandler(
		podIsolationDetector,
		vmiSourceInformer.GetStore(),
		vsock.NewDefaultDialer(podIsolationDetector, app.vsockClientCertManager, app.caManager),
	)

	errCh := make(chan error)
	go app.runServer(errCh, consoleHandler, lifecycleHandler)

	c := make(chan os.Signal, 1)
	signal.Notify(c, os.Interrupt,
		syscall.SIGHUP,
		syscall.SIGINT,
		syscall.SIGTERM,
		syscall.SIGQUIT,
	)
	// start graceful shutdown handler
	go func() {
		connectionInterval := 10 * time.Second
		connectionTimeout := time.Duration(app.gracefulShutdownSeconds) * time.Second

		s := <-c
		log.Log.Infof("Received signal %s, initiating graceful shutdown", s.String())

		metrics.SetVirtHandlerNotReady()

		// This triggers the migration proxy to no longer accept new connections
		migrationProxy.InitiateGracefulShutdown()

		err := virtwait.PollImmediately(connectionInterval, connectionTimeout, func(_ context.Context) (done bool, err error) {
			count := migrationProxy.OpenListenerCount()
			if count > 0 {
				log.Log.Infof("waiting for %d migration listeners to terminate", count)
				return false, nil
			}
			return true, nil
		})

		if err != nil {
			errCh <- fmt.Errorf("Timed out waiting for migration listeners to terminate: %v", err)
		} else {
			doneCh <- "migration proxy cleanly shutdown"
		}
	}()

	// wait exit condition
	select {
	case err := <-errCh:
		log.Log.Reason(err).Errorf("exiting due to error")
		panic(err)
	case doneMsg := <-doneCh:
		log.Log.Infof("cleanly exiting with reason: %s", doneMsg)
	}
}

// Update virt-handler log verbosity on relevant config changes
func (app *virtHandlerApp) shouldChangeLogVerbosity() {
	verbosity := app.clusterConfig.GetVirtHandlerVerbosity(app.HostOverride)
	log.Log.SetVerbosityLevel(int(verbosity))
	log.Log.V(2).Infof("set verbosity to %d", verbosity)
}

// Update virt-handler rate limiter
func (app *virtHandlerApp) shouldChangeRateLimiter() {
	config := app.clusterConfig.GetConfig()
	qps := config.HandlerConfiguration.RestClient.RateLimiter.TokenBucketRateLimiter.QPS
	burst := config.HandlerConfiguration.RestClient.RateLimiter.TokenBucketRateLimiter.Burst
	app.reloadableRateLimiter.Set(flowcontrol.NewTokenBucketRateLimiter(qps, burst))
	log.Log.V(2).Infof("setting rate limiter to %v QPS and %v Burst", qps, burst)
}

func (app *virtHandlerApp) installKubevirtSeccompProfile() {
	if err := seccomp.InstallPolicy(app.KubeletRoot); err != nil {
		log.DefaultLogger().Errorf("Failed to install Kubevirt Seccomp profile, %v", err)
		return
	}
	log.DefaultLogger().Infof("Kubevirt Seccomp profile was installed at %s", app.KubeletRoot)
}

func (app *virtHandlerApp) runPrometheusServer(errCh chan error) {
	mux := restful.NewContainer()
	webService := new(restful.WebService)
	webService.Path("/").Consumes(restful.MIME_JSON).Produces(restful.MIME_JSON)
	webService.Route(webService.GET("/healthz").To(healthz.KubeConnectionHealthzFuncFactory(app.clusterConfig, apiHealthVersion)).Doc("Health endpoint"))

	componentProfiler := profiler.NewProfileManager(app.clusterConfig)
	webService.Route(webService.GET("/start-profiler").To(componentProfiler.HandleStartProfiler).Doc("start profiler endpoint"))
	webService.Route(webService.GET("/stop-profiler").To(componentProfiler.HandleStopProfiler).Doc("stop profiler endpoint"))
	webService.Route(webService.GET("/dump-profiler").To(componentProfiler.HandleDumpProfiler).Doc("dump profiler results endpoint"))

	mux.Add(webService)
	log.Log.V(1).Infof("metrics: max concurrent requests=%d", app.MaxRequestsInFlight)
	mux.Handle("/metrics", metricshandler.Handler(app.MaxRequestsInFlight))
	server := http.Server{
		Addr:      app.ServiceListen.Address(),
		Handler:   mux,
		TLSConfig: app.promTLSConfig,
		// Disable HTTP/2
		// See CVE-2023-44487
		TLSNextProto: map[string]func(*http.Server, *tls.Conn, http.Handler){},
	}
	errCh <- server.ListenAndServeTLS("", "")
}

func (app *virtHandlerApp) runVMStatsServer(vmStatsHandler *vmstats.VMStatsHandler) {
	mux := restful.NewContainer()
	webService := new(restful.WebService)
	webService.Path("/").Consumes(restful.MIME_JSON).Produces(restful.MIME_JSON)
	webService.Route(webService.POST("/v1/vmstats").
		To(vmStatsHandler.GetVMStats).
		Produces(restful.MIME_JSON).
		Consumes(restful.MIME_JSON).
		Returns(http.StatusOK, "OK", map[string]*vmstats.VMStatsResult{}))
	mux.Add(webService)
	server := http.Server{
		Addr:      fmt.Sprintf("%s:%d", app.ServiceListen.BindAddress, app.vmStatsServerPort),
		Handler:   mux,
		TLSConfig: app.vmStatsTLSConfig,
		// Disable HTTP/2
		// See CVE-2023-44487
		TLSNextProto: map[string]func(*http.Server, *tls.Conn, http.Handler){},
	}
	server.ListenAndServeTLS("", "")
}

func (app *virtHandlerApp) runServer(errCh chan error, consoleHandler *rest.ConsoleHandler, lifecycleHandler *rest.LifecycleHandler) {
	ws := new(restful.WebService)
	ws.Route(ws.GET("/v1/namespaces/{namespace}/virtualmachineinstances/{name}/console").To(consoleHandler.SerialHandler))
	ws.Route(ws.GET("/v1/namespaces/{namespace}/virtualmachineinstances/{name}/vnc").To(consoleHandler.VNCHandler).
		Param(restful.QueryParameter("preserveSession", "Connect only if ongoing session is not disturbed")))
	ws.Route(ws.GET("/v1/namespaces/{namespace}/virtualmachineinstances/{name}/vnc/screenshot").To(lifecycleHandler.ScreenshotRequestHandler))
	ws.Route(ws.GET("/v1/namespaces/{namespace}/virtualmachineinstances/{name}/usbredir").To(consoleHandler.USBRedirHandler))
	ws.Route(ws.PUT("/v1/namespaces/{namespace}/virtualmachineinstances/{name}/backup").To(lifecycleHandler.BackupHandler))
	ws.Route(ws.PUT("/v1/namespaces/{namespace}/virtualmachineinstances/{name}/pause").To(lifecycleHandler.PauseHandler))
	ws.Route(ws.PUT("/v1/namespaces/{namespace}/virtualmachineinstances/{name}/unpause").To(lifecycleHandler.UnpauseHandler))
	ws.Route(ws.PUT("/v1/namespaces/{namespace}/virtualmachineinstances/{name}/freeze").To(lifecycleHandler.FreezeHandler).Reads(v1.FreezeUnfreezeTimeout{}))
	ws.Route(ws.PUT("/v1/namespaces/{namespace}/virtualmachineinstances/{name}/unfreeze").To(lifecycleHandler.UnfreezeHandler))
	ws.Route(ws.PUT("/v1/namespaces/{namespace}/virtualmachineinstances/{name}/externalsnapshot").To(lifecycleHandler.ExternalSnapshotHandler).Reads(v1.SnapshotOverlayOptions{}))
	ws.Route(ws.PUT("/v1/namespaces/{namespace}/virtualmachineinstances/{name}/commitsnapshot").To(lifecycleHandler.CommitSnapshotHandler).Reads(v1.SnapshotOverlayOptions{}))
	ws.Route(ws.PUT("/v1/namespaces/{namespace}/virtualmachineinstances/{name}/softreboot").To(lifecycleHandler.SoftRebootHandler))
	ws.Route(ws.PUT("/v1/namespaces/{namespace}/virtualmachineinstances/{name}/reset").To(lifecycleHandler.ResetHandler))
	ws.Route(ws.GET("/v1/namespaces/{namespace}/virtualmachineinstances/{name}/guestosinfo").To(lifecycleHandler.GetGuestInfo).Produces(restful.MIME_JSON).Consumes(restful.MIME_JSON).Returns(http.StatusOK, "OK", v1.VirtualMachineInstanceGuestAgentInfo{}))
	ws.Route(ws.GET("/v1/namespaces/{namespace}/virtualmachineinstances/{name}/userlist").To(lifecycleHandler.GetUsers).Produces(restful.MIME_JSON).Consumes(restful.MIME_JSON).Returns(http.StatusOK, "OK", v1.VirtualMachineInstanceGuestOSUserList{}))
	ws.Route(ws.GET("/v1/namespaces/{namespace}/virtualmachineinstances/{name}/filesystemlist").To(lifecycleHandler.GetFilesystems).Produces(restful.MIME_JSON).Consumes(restful.MIME_JSON).Returns(http.StatusOK, "OK", v1.VirtualMachineInstanceFileSystemList{}))
	ws.Route(ws.GET("/v1/namespaces/{namespace}/virtualmachineinstances/{name}/vsock").Param(restful.QueryParameter("port", "Target VSOCK port")).To(consoleHandler.VSOCKHandler))
	ws.Route(ws.GET("/v1/namespaces/{namespace}/virtualmachineinstances/{name}/sev/fetchcertchain").To(lifecycleHandler.SEVFetchCertChainHandler).Produces(restful.MIME_JSON).Consumes(restful.MIME_JSON).Returns(http.StatusOK, "OK", v1.SEVPlatformInfo{}))
	ws.Route(ws.GET("/v1/namespaces/{namespace}/virtualmachineinstances/{name}/sev/querylaunchmeasurement").To(lifecycleHandler.SEVQueryLaunchMeasurementHandler).Produces(restful.MIME_JSON).Consumes(restful.MIME_JSON).Returns(http.StatusOK, "OK", v1.SEVMeasurementInfo{}))
	ws.Route(ws.PUT("/v1/namespaces/{namespace}/virtualmachineinstances/{name}/sev/injectlaunchsecret").To(lifecycleHandler.SEVInjectLaunchSecretHandler))
	restful.DefaultContainer.Add(ws)
	server := &http.Server{
		Addr:    fmt.Sprintf("%s:%d", app.ServiceListen.BindAddress, app.consoleServerPort),
		Handler: restful.DefaultContainer,
		// we use migration TLS also for console connections (initiated by virt-api)
		TLSConfig:   app.serverTLSConfig,
		IdleTimeout: 60 * time.Second,
	}
	metrics.SetVirtHandlerReady()
	errCh <- server.ListenAndServeTLS("", "")
}

func (app *virtHandlerApp) AddFlags() {
	app.InitFlags()

	app.BindAddress = defaultHost
	app.Port = defaultPort

	app.AddCommonFlags()

	flag.StringVar(&app.HostOverride, "hostname-override", hostOverride,
		"Name under which the node is registered in Kubernetes, where this virt-handler instance is running on")

	flag.StringVar(&app.PodIpAddress, "pod-ip-address", podIpAddress,
		"The pod ip address")

	flag.StringVar(&app.VirtShareDir, "kubevirt-share-dir", util.VirtShareDir,
		"Shared directory between virt-handler and virt-launcher")

	flag.StringVar(&app.VirtPrivateDir, "kubevirt-private-dir", util.VirtPrivateDir,
		"private directory for virt-handler state")

	flag.StringVar(&app.KubeletPodsDir, "kubelet-pods-dir", util.KubeletPodsDir,
		"Path for pod directory (matching host's path for kubelet root)")

	flag.StringVar(&app.KubeletRoot, "kubelet-root", util.KubeletRoot,
		"Path for Kubelet root")

	flag.StringVar(&app.caConfigMapName, "ca-configmap-name", defaultCAConfigMapName,
		"The name of configmap containing CA certificates to authenticate requests presenting client certificates with matching CommonName")

	flag.StringVar(&app.migrationCertFilePath, "migration-client-cert-file", defaultMigrationCertFilePath,
		"Client certificate used to prove the identity of the virt-handler when it must call out during a request")

	flag.StringVar(&app.migrationKeyFilePath, "migration-client-key-file", defaultMigrationKeyFilePath,
		"Private key for the client certificate used to prove the identity of the virt-handler when it must call out during a request")

	flag.StringVar(&app.serverCertFilePath, "tls-cert-file", defaultTlsCertFilePath,
		"File containing the default x509 Certificate for HTTPS")

	flag.StringVar(&app.serverKeyFilePath, "tls-key-file", defaultTlsKeyFilePath,
		"File containing the default x509 private key matching --tls-cert-file")

	flag.BoolVar(&app.externallyManaged, "externally-managed", false,
		"Allow intermediate certificates to be used in building up the chain of trust when certificates are externally managed")

	flag.DurationVar(&app.WatchdogTimeoutDuration, "watchdog-timeout", defaultWatchdogTimeout,
		"Watchdog timeout, the time it takes for unresponsive launcher to be declared as failed")

	// TODO: the Device Plugin API does not allow for infinitely available (shared) devices
	// so the current approach is to register an arbitrary number.
	// This should be deprecated if the API allows for shared resources in the future
	flag.IntVar(&app.MaxDevices, "max-devices", maxDevices,
		"Number of devices to register with Kubernetes device plugin framework")

	flag.IntVar(&app.MaxRequestsInFlight, "max-metric-requests", maxRequestsInFlight,
		"Number of concurrent requests to the metrics endpoint")

	flag.IntVar(&app.consoleServerPort, "console-server-port", defaultConsoleServerPort,
		"The port virt-handler listens on for console requests")

	flag.IntVar(&app.vmStatsServerPort, "vmstats-server-port", defaultVMStatsServerPort,
		"The port virt-handler listens on for vmstats requests")

	flag.IntVar(&app.domainResyncPeriodSeconds, "domain-resync-period-seconds", defaultDomainResyncPeriodSeconds,
		"Recurring period for resyncing all known virt-launcher domains.")

	flag.IntVar(&app.gracefulShutdownSeconds, "graceful-shutdown-seconds", defaultGracefulShutdownSeconds,
		"The number of seconds to wait for existing migration connections to close before shutting down virt-handler.")

	flag.BoolVar(&app.enableNodeLabeller, "enable-node-labeller", true,
		"Enable Node Labeller controller.")
	flag.StringArrayVar(&app.migrationCNTypes, "migration-cn-types", defaultCNTypes, "The Common Name types that should be asserted for migration connections")

	flag.StringVar(&app.vsockClientCertFilePath, "vsock-client-cert-file", defaultVsockClientCertFilePath,
		"Client certificate used to prove the identity of the virt-handler to in-guest vsock agent")

	flag.StringVar(&app.vsockClientKeyFilePath, "vsock-client-key-file", defaultVsockClientKeyFilePath,
		"Private key for the client certificate used to prove the identity of the virt-handler to in-guest vsock agent")

}

func (app *virtHandlerApp) setupTLS(factory controller.KubeInformerFactory) error {
	kubevirtCAConfigInformer := factory.KubeVirtCAConfigMap()
	kubevirtCAConfigInformer.SetWatchErrorHandler(func(r *cache.Reflector, err error) {
		apiHealthVersion.Clear()
		cache.DefaultWatchErrorHandler(context.TODO(), r, err)
	})
	app.caManager = kvtls.NewCAManager(kubevirtCAConfigInformer.GetStore(), app.namespace, app.caConfigMapName)

	app.promTLSConfig = kvtls.SetupPromTLS(app.servercertmanager, app.clusterConfig)
	app.serverTLSConfig = kvtls.SetupTLSForVirtHandlerServer(app.caManager, app.servercertmanager, app.externallyManaged, app.clusterConfig, []string{"virt-handler"})
	app.migrationServerTLSConfig = kvtls.SetupTLSForVirtHandlerServer(app.caManager, app.servercertmanager, app.externallyManaged, app.clusterConfig, app.migrationCNTypes)
	app.migrationClientTLSConfig = kvtls.SetupTLSForVirtHandlerClients(app.caManager, app.migrationCertManager, app.externallyManaged)
	app.vmStatsTLSConfig = kvtls.SetupTLSForVirtHandlerServer(app.caManager, app.servercertmanager, app.externallyManaged, app.clusterConfig, []string{"monitoring"})

	return nil
}

func getMachines(capabilities libvirtxml.Caps) []libvirtxml.CapsGuestMachine {
	var machines []libvirtxml.CapsGuestMachine
	for _, guest := range capabilities.Guests {
		machines = append(machines, guest.Arch.Machines...)
	}
	return machines
}

func main() {
	app := &virtHandlerApp{}
	service.Setup(app)
	log.InitializeLogging("virt-handler")
	app.Run()
}
