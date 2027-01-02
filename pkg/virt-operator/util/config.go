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

package util

import (
	// #nosec sha1 used to calculate hash to identify the deployment and not as cryptographic info
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"reflect"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"

	k8sv1 "k8s.io/api/core/v1"

	v1 "kubevirt.io/api/core/v1"
	"kubevirt.io/client-go/log"

	virtconfig "kubevirt.io/kubevirt/pkg/virt-config"
	"kubevirt.io/kubevirt/pkg/virt-config/featuregate"
)

const (
	// Name of env var containing the operator's image name
	// Deprecated. Use VirtOperatorImageEnvName instead
	OldOperatorImageEnvName                   = "OPERATOR_IMAGE"
	VirtOperatorImageEnvName                  = "VIRT_OPERATOR_IMAGE"
	VirtApiImageEnvName                       = "VIRT_API_IMAGE"
	VirtControllerImageEnvName                = "VIRT_CONTROLLER_IMAGE"
	VirtHandlerImageEnvName                   = "VIRT_HANDLER_IMAGE"
	VirtLauncherImageEnvName                  = "VIRT_LAUNCHER_IMAGE"
	VirtExportProxyImageEnvName               = "VIRT_EXPORTPROXY_IMAGE"
	VirtExportServerImageEnvName              = "VIRT_EXPORTSERVER_IMAGE"
	VirtSynchronizationControllerImageEnvName = "VIRT_SYNCHRONIZATIONCONTROLLER_IMAGE"
	GsImageEnvName                            = "GS_IMAGE"
	PrHelperImageEnvName                      = "PR_HELPER_IMAGE"
	SidecarShimImageEnvName                   = "SIDECAR_SHIM_IMAGE"
	VirtTemplateApiserverImageEnvName         = "VIRT_TEMPLATE_APISERVER_IMAGE"
	VirtTemplateControllerImageEnvName        = "VIRT_TEMPLATE_CONTROLLER_IMAGE"
	RunbookURLTemplate                        = "RUNBOOK_URL_TEMPLATE"

	KubeVirtVersionEnvName = "KUBEVIRT_VERSION"
	// Deprecated, use TargetDeploymentConfig instead
	TargetInstallNamespace = "TARGET_INSTALL_NAMESPACE"
	// Deprecated, use TargetDeploymentConfig instead
	TargetImagePullPolicy = "TARGET_IMAGE_PULL_POLICY"
	// JSON containing all relevant deployment properties, replaces TargetInstallNamespace and TargetImagePullPolicy
	TargetDeploymentConfig = "TARGET_DEPLOYMENT_CONFIG"

	// these names need to match field names from KubeVirt Spec if they are set from there
	AdditionalPropertiesNamePullPolicy = "ImagePullPolicy"
	AdditionalPropertiesPullSecrets    = "ImagePullSecrets"

	// lookup key in AdditionalProperties
	AdditionalPropertiesMonitorNamespace = "MonitorNamespace"

	// lookup key in AdditionalProperties
	AdditionalPropertiesServiceMonitorNamespace = "ServiceMonitorNamespace"

	// lookup key in AdditionalProperties
	AdditionalPropertiesMonitorServiceAccount = "MonitorAccount"

	// lookup key in AdditionalProperties
	AdditionalPropertiesMigrationNetwork = "MigrationNetwork"

	// lookup key in AdditionalProperties: presence means migration network fallback is allowed
	AdditionalPropertiesAllowMigrationNetworkFallback = "AllowMigrationNetworkFallback"

	// lookup key in AdditionalProperties
	AdditionalPropertiesCrossClusterMigrationNetwork = "CrossClusterMigrationNetwork"

	// lookup key in AdditionalProperties — presence means Proxy datapath is selected
	AdditionalPropertiesDecentralizedLiveMigrationProxy = "DecentralizedLiveMigrationProxy"

	// DecentralizedLiveMigrationProxyEnvName is set on synchronization-controller pods
	// when the Proxy datapath template is selected (including virt-handler migration
	// cert mounts). The binary keys Proxy cert loading and proxy init off this env
	// so old Direct-template pods stay in Direct mode during rollout even if live
	// ClusterConfig already reports Proxy enabled.
	DecentralizedLiveMigrationProxyEnvName = "DECENTRALIZED_LIVE_MIGRATION_PROXY"

	// lookup key in AdditionalProperties
	AdditionalPropertiesPersistentReservationEnabled = "PersistentReservationEnabled"

	// lookup key in AdditionalProperties
	AdditionalPropertiesVirtTemplateDeploymentEnabled = "VirtTemplateDeploymentEnabled"

	// lookup key in AdditionalProperties
	AdditionalPropertiesHypervisorName = "HypervisorName"

	// lookup key in AdditionalProperties
	AdditionalPropertiesOptOutRoleAggregation = "OptOutRoleAggregation"

	// lookup key in AdditionalProperties
	AdditionalPropertiesVMStatsCollectorEnabled = "VMStatsCollectorEnabled"

	// lookup key in AdditionalProperties
	AdditionalPropertiesPluginsEnabled = "PluginsEnabled"

	// lookup key in AdditionalProperties
	AdditionalPropertiesSynchronizationPort       = "SynchronizationPort"
	DefaultSynchronizationPort              int32 = 9185

	// account to use if one is not explicitly named
	DefaultMonitorAccount = "prometheus-k8s"

	// lookup keys in AdditionalProperties
	ImagePrefixKey      = "imagePrefix"
	ProductNameKey      = "productName"
	ProductComponentKey = "productComponent"
	ProductVersionKey   = "productVersion"

	// the regex used to parse the operator image
	operatorImageRegex = "^(.*)/(.*)virt-operator([@:].*)?$"

	// #nosec 101, the variable is not holding any credential
	// Prefix for env vars that will be passed along
	PassthroughEnvPrefix = "KV_IO_EXTRA_ENV_"
)

// DefaultMonitorNamespaces holds a set of well known prometheus-operator namespaces.
// Ordering in the list matters. First entries have precedence.
var DefaultMonitorNamespaces = []string{
	"openshift-monitoring", // default namespace in openshift
	"monitoring",           // default namespace of https://github.com/prometheus-operator/kube-prometheus
}

type ComponentImages struct {
	VirtOperatorImage                  string `json:"virtOperatorImage,omitempty" optional:"true"`
	VirtApiImage                       string `json:"virtApiImage,omitempty" optional:"true"`
	VirtControllerImage                string `json:"virtControllerImage,omitempty" optional:"true"`
	VirtHandlerImage                   string `json:"virtHandlerImage,omitempty" optional:"true"`
	VirtLauncherImage                  string `json:"virtLauncherImage,omitempty" optional:"true"`
	VirtExportProxyImage               string `json:"virtExportProxyImage,omitempty" optional:"true"`
	VirtExportServerImage              string `json:"virtExportServerImage,omitempty" optional:"true"`
	VirtSynchronizationControllerImage string `json:"virtSynchronizationControllerImage,omitempty" optional:"true"`
	VirtTemplateApiserverImage         string `json:"virtTemplateApiserverImage,omitempty" optional:"true"`
	VirtTemplateControllerImage        string `json:"virtTemplateControllerImage,omitempty" optional:"true"`
	GsImage                            string `json:"GsImage,omitempty" optional:"true"`
	PrHelperImage                      string `json:"PrHelperImage,omitempty" optional:"true"`
	SidecarShimImage                   string `json:"SidecarShimImage,omitempty" optional:"true"`
}

type KubeVirtDeploymentConfig struct {
	ID          string `json:"id,omitempty" optional:"true"`
	Namespace   string `json:"namespace,omitempty" optional:"true"`
	Registry    string `json:"registry,omitempty" optional:"true"`
	ImagePrefix string `json:"imagePrefix,omitempty" optional:"true"`

	// the KubeVirt version
	// matches the image tag, if tags are used, either by the manifest, or by the KubeVirt CR
	// used on the KubeVirt CR status and on annotations, and for determining up-/downgrade paths
	KubeVirtVersion string `json:"kubeVirtVersion,omitempty" optional:"true"`

	// the images names of every image we use
	ComponentImages
	// everything else, which can e.g. come from KubeVirt CR spec
	AdditionalProperties map[string]string `json:"additionalProperties,omitempty" optional:"true"`

	// environment variables from virt-operator to pass along
	PassthroughEnvVars map[string]string `json:"passthroughEnvVars,omitempty" optional:"true"`

	// synchronization controller placement configuration
	SynchronizationPlacement *v1.ComponentConfig `json:"synchronizationPlacement,omitempty" optional:"true"`
}

var DefaultEnvVarManager EnvVarManager = EnvVarManagerImpl{}

func GetTargetConfigFromKV(kv *v1.KubeVirt) *KubeVirtDeploymentConfig {
	return GetTargetConfigFromKVWithEnvVarManager(kv, DefaultEnvVarManager)
}

func GetTargetConfigFromKVWithEnvVarManager(kv *v1.KubeVirt, envVarManager EnvVarManager) *KubeVirtDeploymentConfig {
	additionalProperties := getKVMapFromSpec(kv.Spec)
	if kv.Spec.Configuration.MigrationConfiguration != nil &&
		kv.Spec.Configuration.MigrationConfiguration.Network != nil {
		additionalProperties[AdditionalPropertiesMigrationNetwork] = *kv.Spec.Configuration.MigrationConfiguration.Network
	}

	// virt-handler and the synchronization controllers read allowMigrationNetworkFallback once at
	// startup. Record it in AdditionalProperties so that flipping it changes the install-strategy
	// ID and rolls those pods, the same way a migration network change does.
	if kv.Spec.Configuration.MigrationConfiguration != nil &&
		kv.Spec.Configuration.MigrationConfiguration.AllowMigrationNetworkFallback != nil &&
		*kv.Spec.Configuration.MigrationConfiguration.AllowMigrationNetworkFallback {
		additionalProperties[AdditionalPropertiesAllowMigrationNetworkFallback] = ""
	}

	// TODO: consider passing in clusterconfig and use it's existing persistent reservation enabled state
	if prcfg := kv.Spec.Configuration.PersistentReservationConfiguration; prcfg != nil && prcfg.Enabled != nil {
		if *prcfg.Enabled {
			additionalProperties[AdditionalPropertiesPersistentReservationEnabled] = ""
		}
	} else {
		if devcfg := kv.Spec.Configuration.DeveloperConfiguration; devcfg != nil &&
			slices.Contains(devcfg.FeatureGates, featuregate.PersistentReservation) {
			additionalProperties[AdditionalPropertiesPersistentReservationEnabled] = ""
		}
	}

	// Only attach cross-cluster Multus network when Proxy datapath is selected.
	// Record Proxy mode itself in AdditionalProperties so Direct↔Proxy flips
	// change the install-strategy ID and roll out synchronization controllers
	// even when crossClusterNetwork is unset.
	if isFeatureGateEnabledInKvConfig(&kv.Spec.Configuration, featuregate.CrossClusterMigrationProxy) {
		if kv.Spec.Configuration.MigrationConfiguration != nil &&
			kv.Spec.Configuration.MigrationConfiguration.DecentralizedLiveMigrationDatapath != nil &&
			*kv.Spec.Configuration.MigrationConfiguration.DecentralizedLiveMigrationDatapath == v1.DecentralizedLiveMigrationDatapathProxy {
			additionalProperties[AdditionalPropertiesDecentralizedLiveMigrationProxy] = ""
			if kv.Spec.Configuration.MigrationConfiguration.CrossClusterNetwork != nil {
				additionalProperties[AdditionalPropertiesCrossClusterMigrationNetwork] = *kv.Spec.Configuration.MigrationConfiguration.CrossClusterNetwork
			}
		}
	}

	if isFeatureGateEnabledInKvConfig(&kv.Spec.Configuration, featuregate.Template) {
		virtTemplateDeployment := kv.Spec.Configuration.VirtTemplateDeployment
		if virtTemplateDeployment == nil || virtTemplateDeployment.Enabled == nil || *virtTemplateDeployment.Enabled {
			additionalProperties[AdditionalPropertiesVirtTemplateDeploymentEnabled] = ""
		}
	}

	hypervisor := virtconfig.GetHypervisorFromKvConfig(&kv.Spec.Configuration, isFeatureGateEnabledInKvConfig(&kv.Spec.Configuration, featuregate.ConfigurableHypervisor))
	additionalProperties[AdditionalPropertiesHypervisorName] = hypervisor.Name

	if isFeatureGateEnabledInKvConfig(&kv.Spec.Configuration, featuregate.VMStatsCollector) {
		additionalProperties[AdditionalPropertiesVMStatsCollectorEnabled] = ""
	}

	if isFeatureGateEnabledInKvConfig(&kv.Spec.Configuration, featuregate.PluginsGate) {
		additionalProperties[AdditionalPropertiesPluginsEnabled] = ""
	}

	if isFeatureGateEnabledInKvConfig(&kv.Spec.Configuration, featuregate.OptOutRoleAggregation) {
		if kv.Spec.Configuration.RoleAggregationStrategy != nil &&
			*kv.Spec.Configuration.RoleAggregationStrategy == v1.RoleAggregationStrategyManual {
			additionalProperties[AdditionalPropertiesOptOutRoleAggregation] = ""
		}
	}
	// don't use status.target* here, as that is always set, but we need to know if it was set by the spec and with that
	// overriding shasums from env vars
	return getConfig(kv.Spec.ImageRegistry,
		kv.Spec.ImageTag,
		kv.Namespace,
		additionalProperties,
		envVarManager,
		kv.Spec.SynchronizationPlacement)
}

func isFeatureGateEnabledInKvConfig(kvConfig *v1.KubeVirtConfiguration, fg string) bool {
	return featuregate.IsEnabled(fg, kvConfig.DeveloperConfiguration)
}

func getKVMapFromSpec(spec v1.KubeVirtSpec) map[string]string {
	kvMap := make(map[string]string)
	v := reflect.ValueOf(spec)
	for i := 0; i < v.NumField(); i++ {
		name := v.Type().Field(i).Name
		if name == "ImageTag" || name == "ImageRegistry" {
			// these are handled in the root deployment config already
			continue
		}
		if name == "ImagePullSecrets" {
			value, err := json.Marshal(v.Field(i).Interface())
			if err != nil {
				fmt.Printf("Cannot encode ImagePullsecrets to JSON %v", err)
			} else {
				kvMap[name] = string(value)
			}
			continue
		}
		value := v.Field(i).String()
		kvMap[name] = value
	}
	return kvMap
}

func GetOperatorImageWithEnvVarManager(envVarManager EnvVarManager) string {
	image := envVarManager.Getenv(VirtOperatorImageEnvName)
	if image != "" {
		return image
	}

	return envVarManager.Getenv(OldOperatorImageEnvName)
}

func getImagePrefix(parsedImage [][]string) string {
	if len(parsedImage) == 1 {
		return parsedImage[0][2]
	}
	return ""
}

func getImageRegistry(parsedImage [][]string) string {
	if len(parsedImage) == 1 {
		return parsedImage[0][1]

	}
	return ""
}

func getTag(parsedImage [][]string, kubeVirtVersion string) string {
	if len(parsedImage) != 1 {
		return kubeVirtVersion

	}
	version := parsedImage[0][3]
	if version == "" {
		return "latest"
	} else if after, ok := strings.CutPrefix(version, ":"); ok {
		return after
	} else {
		// we have a shasum... chances are high that we get the shasums for the other images as well from env vars,
		// but as a fallback use latest tag
		return kubeVirtVersion
	}
}

func getConfig(providedRegistry, providedTag, namespace string, additionalProperties map[string]string, envVarManager EnvVarManager, synchronizationPlacement *v1.ComponentConfig) *KubeVirtDeploymentConfig {
	if envVarManager == nil {
		envVarManager = DefaultEnvVarManager
	}

	// get registry and tag/shasum from operator image
	imageString := GetOperatorImageWithEnvVarManager(envVarManager)
	imageRegEx := regexp.MustCompile(operatorImageRegex)
	parsedImage := imageRegEx.FindAllStringSubmatch(imageString, 1)
	kubeVirtVersion := envVarManager.Getenv(KubeVirtVersionEnvName)
	if kubeVirtVersion == "" {
		kubeVirtVersion = "latest"
	}

	imagePrefix, useStoredImagePrefix := additionalProperties[ImagePrefixKey]
	if !useStoredImagePrefix {
		imagePrefix = getImagePrefix(parsedImage)
	}
	operatorImage := ""
	registry, tag := getImageRegistry(parsedImage), getTag(parsedImage, kubeVirtVersion)
	if providedRegistry == "" && providedTag == "" {
		operatorImage = imageString
	} else {
		if providedRegistry != "" {
			registry = providedRegistry
		}
		if providedTag != "" {
			tag = providedTag
		}
		operatorImagePrefix := imagePrefix
		if !useStoredImagePrefix {
			operatorImagePrefix = ""
		}
		version := fmt.Sprintf(":%s", tag)
		operatorImage = fmt.Sprintf("%s/%s%s", registry, fmt.Sprintf("%s%s", operatorImagePrefix, "virt-operator"), version)
	}

	passthroughEnv := GetPassthroughEnvWithEnvVarManager(envVarManager)

	apiImage := envVarManager.Getenv(VirtApiImageEnvName)
	controllerImage := envVarManager.Getenv(VirtControllerImageEnvName)
	handlerImage := envVarManager.Getenv(VirtHandlerImageEnvName)
	launcherImage := envVarManager.Getenv(VirtLauncherImageEnvName)
	exportProxyImage := envVarManager.Getenv(VirtExportProxyImageEnvName)
	exportServerImage := envVarManager.Getenv(VirtExportServerImageEnvName)
	synchronizationControllerImage := envVarManager.Getenv(VirtSynchronizationControllerImageEnvName)
	virtTemplateApiserverImage := envVarManager.Getenv(VirtTemplateApiserverImageEnvName)
	virtTemplateControllerImage := envVarManager.Getenv(VirtTemplateControllerImageEnvName)
	GsImage := envVarManager.Getenv(GsImageEnvName)
	PrHelperImage := envVarManager.Getenv(PrHelperImageEnvName)
	SidecarShimImage := envVarManager.Getenv(SidecarShimImageEnvName)

	return newDeploymentConfigWithTag(registry, imagePrefix, tag, namespace, operatorImage, apiImage, controllerImage, handlerImage, launcherImage, exportProxyImage, exportServerImage, synchronizationControllerImage, virtTemplateApiserverImage, virtTemplateControllerImage, GsImage, PrHelperImage, SidecarShimImage, additionalProperties, passthroughEnv, synchronizationPlacement)
}

func VerifyEnv() error {
	return VerifyEnvWithEnvVarManager(DefaultEnvVarManager)
}

func VerifyEnvWithEnvVarManager(envVarManager EnvVarManager) error {
	// ensure the operator image is valid
	imageString := GetOperatorImageWithEnvVarManager(envVarManager)
	if imageString == "" {
		return fmt.Errorf("cannot find virt-operator's image")
	}

	return nil
}

func GetPassthroughEnv() map[string]string {
	return GetPassthroughEnvWithEnvVarManager(DefaultEnvVarManager)
}

func GetPassthroughEnvWithEnvVarManager(envVarManager EnvVarManager) map[string]string {
	passthroughEnv := map[string]string{}

	for _, env := range envVarManager.Environ() {
		if strings.HasPrefix(env, PassthroughEnvPrefix) {
			split := strings.Split(env, "=")
			passthroughEnv[strings.TrimPrefix(split[0], PassthroughEnvPrefix)] = split[1]
		}
	}

	return passthroughEnv
}

func newDeploymentConfigWithTag(registry, imagePrefix, tag, namespace, operatorImage, apiImage, controllerImage, handlerImage, launcherImage, exportProxyImage, exportServerImage, synchronizationControllerImage, virtTemplateApiserverImage, virtTemplateControllerImage, gsImage, prHelperImage, sidecarShimImage string, kvSpec, passthroughEnv map[string]string, synchronizationPlacement *v1.ComponentConfig) *KubeVirtDeploymentConfig {
	c := &KubeVirtDeploymentConfig{
		Registry:                           registry,
		ImagePrefix:                        imagePrefix,
		KubeVirtVersion:                    tag,
		VirtOperatorImage:                  operatorImage,
		VirtApiImage:                       apiImage,
		VirtControllerImage:                controllerImage,
		VirtHandlerImage:                   handlerImage,
		VirtLauncherImage:                  launcherImage,
		VirtExportProxyImage:               exportProxyImage,
		VirtExportServerImage:              exportServerImage,
		VirtSynchronizationControllerImage: synchronizationControllerImage,
		VirtTemplateApiserverImage:         virtTemplateApiserverImage,
		VirtTemplateControllerImage:        virtTemplateControllerImage,
		GsImage:                            gsImage,
		PrHelperImage:                      prHelperImage,
		SidecarShimImage:                   sidecarShimImage,
		Namespace:                          namespace,
		AdditionalProperties:               kvSpec,
		PassthroughEnvVars:                 passthroughEnv,
		SynchronizationPlacement:           synchronizationPlacement,
	}
	c.generateInstallStrategyID()
	return c
}

func (c *KubeVirtDeploymentConfig) GetComponentImages() ComponentImages {
	return c.ComponentImages
}

func (c *KubeVirtDeploymentConfig) GetOperatorVersion() string {
	if digest := DigestFromImageName(c.VirtOperatorImage); digest != "" {
		return digest
	}

	return c.KubeVirtVersion
}

func (c *KubeVirtDeploymentConfig) GetApiVersion() string {
	if digest := DigestFromImageName(c.VirtApiImage); digest != "" {
		return digest
	}

	return c.KubeVirtVersion
}

func (c *KubeVirtDeploymentConfig) GetControllerVersion() string {
	if digest := DigestFromImageName(c.VirtControllerImage); digest != "" {
		return digest
	}

	return c.KubeVirtVersion
}

func (c *KubeVirtDeploymentConfig) GetHandlerVersion() string {
	if digest := DigestFromImageName(c.VirtHandlerImage); digest != "" {
		return digest
	}

	return c.KubeVirtVersion
}

func (c *KubeVirtDeploymentConfig) GetLauncherVersion() string {
	if digest := DigestFromImageName(c.VirtLauncherImage); digest != "" {
		return digest
	}

	return c.KubeVirtVersion
}

func (c *KubeVirtDeploymentConfig) GetExportProxyVersion() string {
	if digest := DigestFromImageName(c.VirtExportProxyImage); digest != "" {
		return digest
	}

	return c.KubeVirtVersion
}

func (c *KubeVirtDeploymentConfig) GetSynchronizationControllerVersion() string {
	if digest := DigestFromImageName(c.VirtSynchronizationControllerImage); digest != "" {
		return digest
	}

	return c.KubeVirtVersion
}

func (c *KubeVirtDeploymentConfig) GetExportServerVersion() string {
	if digest := DigestFromImageName(c.VirtExportServerImage); digest != "" {
		return digest
	}

	return c.KubeVirtVersion
}

func (c *KubeVirtDeploymentConfig) GetPrHelperVersion() string {
	return c.KubeVirtVersion
}

func (c *KubeVirtDeploymentConfig) GetSidecarShimVersion() string {
	return c.KubeVirtVersion
}

func (c *KubeVirtDeploymentConfig) GetKubeVirtVersion() string {
	return c.KubeVirtVersion
}

func (c *KubeVirtDeploymentConfig) GetImageRegistry() string {
	return c.Registry
}

func (c *KubeVirtDeploymentConfig) GetImagePrefix() string {
	return c.ImagePrefix
}

// GetHandlerImage returns the configured override, or falls back to the
// registry/prefix/version convention (see AddVersionSeparatorPrefix).
func (c *KubeVirtDeploymentConfig) GetHandlerImage() string {
	if c.VirtHandlerImage != "" {
		return c.VirtHandlerImage
	}
	version := c.GetHandlerVersion()
	if !strings.HasPrefix(version, "{{if") {
		version = ":" + version
	}
	return fmt.Sprintf("%s/%svirt-handler%s", c.GetImageRegistry(), c.GetImagePrefix(), version)
}

func (c *KubeVirtDeploymentConfig) GetExtraEnv() map[string]string {
	return c.PassthroughEnvVars
}

func (c *KubeVirtDeploymentConfig) SetTargetDeploymentConfig(kv *v1.KubeVirt) error {
	kv.Status.TargetKubeVirtVersion = c.GetKubeVirtVersion()
	kv.Status.TargetKubeVirtRegistry = c.GetImageRegistry()
	kv.Status.TargetDeploymentID = c.GetDeploymentID()
	json, err := c.GetJson()
	kv.Status.TargetDeploymentConfig = json
	return err
}

func SetDefaultArchitecture(kv *v1.KubeVirt) {
	if kv.Spec.Configuration.ArchitectureConfiguration != nil && kv.Spec.Configuration.ArchitectureConfiguration.DefaultArchitecture != "" {
		kv.Status.DefaultArchitecture = kv.Spec.Configuration.ArchitectureConfiguration.DefaultArchitecture
	} else {
		// only set default architecture in status in the event that it has not been already set previously
		if kv.Status.DefaultArchitecture == "" {
			kv.Status.DefaultArchitecture = runtime.GOARCH
		}
	}
}

func (c *KubeVirtDeploymentConfig) SetObservedDeploymentConfig(kv *v1.KubeVirt) error {
	kv.Status.ObservedKubeVirtVersion = c.GetKubeVirtVersion()
	kv.Status.ObservedKubeVirtRegistry = c.GetImageRegistry()
	kv.Status.ObservedDeploymentID = c.GetDeploymentID()
	json, err := c.GetJson()
	kv.Status.ObservedDeploymentConfig = json
	return err
}

func (c *KubeVirtDeploymentConfig) GetImagePullPolicy() k8sv1.PullPolicy {
	p := c.AdditionalProperties[AdditionalPropertiesNamePullPolicy]
	if p != "" {
		return k8sv1.PullPolicy(p)
	}
	return k8sv1.PullIfNotPresent
}

func (c *KubeVirtDeploymentConfig) GetImagePullSecrets() []k8sv1.LocalObjectReference {
	var data []k8sv1.LocalObjectReference
	s, ok := c.AdditionalProperties[AdditionalPropertiesPullSecrets]
	if !ok {
		return data
	}
	if err := json.Unmarshal([]byte(s), &data); err != nil {
		fmt.Printf("Unable to parse imagePullSecrets: %v\n", err)
		if e, ok := err.(*json.SyntaxError); ok {
			fmt.Printf("syntax error at byte offset %d\n", e.Offset)
		}
		return data
	}
	return data
}

func (c *KubeVirtDeploymentConfig) GetHypervisorName() string {
	value, found := c.AdditionalProperties[AdditionalPropertiesHypervisorName]
	if found {
		return value
	} else {
		return v1.KvmHypervisorName
	}
}

func (c *KubeVirtDeploymentConfig) PersistentReservationEnabled() bool {
	_, enabled := c.AdditionalProperties[AdditionalPropertiesPersistentReservationEnabled]
	return enabled
}

func (c *KubeVirtDeploymentConfig) DecentralizedLiveMigrationProxyEnabled() bool {
	_, enabled := c.AdditionalProperties[AdditionalPropertiesDecentralizedLiveMigrationProxy]
	return enabled
}

func (c *KubeVirtDeploymentConfig) VirtTemplateDeploymentEnabled() bool {
	_, enabled := c.AdditionalProperties[AdditionalPropertiesVirtTemplateDeploymentEnabled]
	return enabled
}

func (c *KubeVirtDeploymentConfig) VMStatsCollectorEnabled() bool {
	_, enabled := c.AdditionalProperties[AdditionalPropertiesVMStatsCollectorEnabled]
	return enabled
}

func (c *KubeVirtDeploymentConfig) OptOutRoleAggregationEnabled() bool {
	_, enabled := c.AdditionalProperties[AdditionalPropertiesOptOutRoleAggregation]
	return enabled
}

func (c *KubeVirtDeploymentConfig) PluginsEnabled() bool {
	_, enabled := c.AdditionalProperties[AdditionalPropertiesPluginsEnabled]
	return enabled
}

func (c *KubeVirtDeploymentConfig) GetMigrationNetwork() *string {
	value, enabled := c.AdditionalProperties[AdditionalPropertiesMigrationNetwork]
	if enabled {
		return &value
	}
	return nil
}

func (c *KubeVirtDeploymentConfig) GetCrossClusterMigrationNetwork() *string {
	value, enabled := c.AdditionalProperties[AdditionalPropertiesCrossClusterMigrationNetwork]
	if enabled {
		return &value
	}
	return nil
}

func (c *KubeVirtDeploymentConfig) GetSynchronizationPlacement() *v1.ComponentConfig {
	return c.SynchronizationPlacement
}

func (c *KubeVirtDeploymentConfig) GetSynchronizationPort() int32 {
	value, enabled := c.AdditionalProperties[AdditionalPropertiesSynchronizationPort]
	if enabled {
		port, err := strconv.Atoi(value)
		if err != nil {
			log.Log.Errorf("Unable to convert %s to integer", value)
		} else {
			return int32(port)
		}

	}
	return DefaultSynchronizationPort
}

/*
if the monitoring namespace field is defiend in kubevirtCR than return it
otherwise we return common monitoring namespaces.
*/
func (c *KubeVirtDeploymentConfig) GetPotentialMonitorNamespaces() []string {
	p := c.AdditionalProperties[AdditionalPropertiesMonitorNamespace]
	if p == "" {
		return DefaultMonitorNamespaces
	}
	return []string{p}
}

func (c *KubeVirtDeploymentConfig) GetServiceMonitorNamespace() string {
	svcMonitorNs := c.AdditionalProperties[AdditionalPropertiesServiceMonitorNamespace]
	return svcMonitorNs
}

func (c *KubeVirtDeploymentConfig) GetMonitorServiceAccountName() string {
	p := c.AdditionalProperties[AdditionalPropertiesMonitorServiceAccount]
	if p == "" {
		return DefaultMonitorAccount
	}
	return p
}

func (c *KubeVirtDeploymentConfig) GetNamespace() string {
	return c.Namespace
}

func (c *KubeVirtDeploymentConfig) GetVerbosity() string {
	// not configurable yet
	return "2"
}

func (c *KubeVirtDeploymentConfig) GetProductComponent() string {
	return c.AdditionalProperties[ProductComponentKey]
}

func (c *KubeVirtDeploymentConfig) GetProductName() string {
	return c.AdditionalProperties[ProductNameKey]
}

func (c *KubeVirtDeploymentConfig) GetProductVersion() string {
	productVersion, ok := c.AdditionalProperties[ProductVersionKey]
	if !ok {
		return c.GetKubeVirtVersion()
	}
	return productVersion
}

func (c *KubeVirtDeploymentConfig) GetProductLabels() (productName, productVersion, productComponent string) {
	productName = c.GetProductName()
	productVersion = c.AdditionalProperties[ProductVersionKey]
	productComponent = c.GetProductComponent()

	invalidLabelPatternErrorMessage := "invalid %s: labels must be 63 characters or less, begin and end with alphanumeric characters, and contain only dot, hyphen or dash"

	if !IsValidLabel(productName) {
		log.Log.Errorf(invalidLabelPatternErrorMessage, "kubevirt.spec.productName")
		productName = ""
	}
	if !IsValidLabel(productVersion) {
		log.Log.Errorf(invalidLabelPatternErrorMessage, "kubevirt.spec.productVersion")
		productVersion = ""
	}
	if !IsValidLabel(productComponent) {
		log.Log.Errorf(invalidLabelPatternErrorMessage, "kubevirt.spec.productComponent")
		productComponent = ""
	}
	if productComponent == "" {
		productComponent = v1.AppComponent
	}
	return productName, productVersion, productComponent
}

func (c *KubeVirtDeploymentConfig) generateInstallStrategyID() {
	// We need an id, which identifies a KubeVirt deployment based on version, registry, namespace, and other
	// changeable properties from the KubeVirt CR. This will be used for identifying the correct install strategy job
	// and configmap
	// Calculate a sha over all those properties
	// #nosec CWE: 326 - Use of weak cryptographic primitive (http://cwe.mitre.org/data/definitions/326.html)
	// reason: sha1 is not used for encryption but for creating a hash value
	hasher := sha1.New()
	values := getStringFromFields(*c)
	hasher.Write([]byte(values))

	c.ID = hex.EncodeToString(hasher.Sum(nil))
}

// use KubeVirtDeploymentConfig by value because we modify sth just for the ID
func getStringFromFields(c KubeVirtDeploymentConfig) string {
	// image prefix might be empty. In order to get the same ID for missing and empty, remove an empty one
	if prefix, ok := c.AdditionalProperties[ImagePrefixKey]; ok && prefix == "" {
		delete(c.AdditionalProperties, ImagePrefixKey)
	}

	return fieldsToString(reflect.ValueOf(c))
}

func fieldsToString(v reflect.Value) string {
	var result strings.Builder
	for i := 0; i < v.NumField(); i++ {
		fieldName := v.Type().Field(i).Name
		result.WriteString(fieldName)
		field := v.Field(i)
		switch field.Type().Kind() {
		case reflect.Map:
			keys := field.MapKeys()
			nameKeys := make(map[string]reflect.Value, len(keys))
			names := make([]string, 0, len(keys))
			for _, key := range keys {
				name := key.String()
				if name == "" {
					continue
				}
				nameKeys[name] = key
				names = append(names, name)
			}
			sort.Strings(names)
			for _, name := range names {
				key := nameKeys[name]
				val := field.MapIndex(key).String()
				result.WriteString(name)
				result.WriteString(val)
			}
		case reflect.Struct:
			result.WriteString(fieldsToString(field))
		case reflect.String:
			result.WriteString(field.String())
		case reflect.Pointer:
			// Complex nested types (e.g. ComponentConfig → NodePlacement with
			// maps/slices) are not all handled by this switch; marshal instead.
			if !field.IsNil() {
				b, err := json.Marshal(field.Interface())
				if err != nil {
					panic(fmt.Sprintf("fieldsToString unable to marshal field %s: %v", fieldName, err))
				}
				result.WriteString(string(b))
			}
		case reflect.Slice, reflect.Array:
			b, err := json.Marshal(field.Interface())
			if err != nil {
				panic(fmt.Sprintf("fieldsToString unable to marshal field %s: %v", fieldName, err))
			}
			result.WriteString(string(b))
		default:
			panic(fmt.Sprintf("fieldsToString unable to handle field %s", fieldName))
		}
	}
	return result.String()
}

func (c *KubeVirtDeploymentConfig) GetDeploymentID() string {
	return c.ID
}

func (c *KubeVirtDeploymentConfig) GetJson() (string, error) {
	json, err := json.Marshal(c)
	if err != nil {
		return "", err
	}
	return string(json), nil
}

func NewEnvVarMap(envMap map[string]string) []k8sv1.EnvVar {
	env := []k8sv1.EnvVar{}

	for k, v := range envMap {
		env = append(env, k8sv1.EnvVar{Name: k, Value: v})
	}

	return env
}

func IsValidLabel(label string) bool {
	// First and last character must be alphanumeric
	// middle chars can be alphanumeric, or dot hyphen or dash
	// entire string must not exceed 63 chars
	r := regexp.MustCompile(`^([a-z0-9A-Z]([a-z0-9A-Z\-\_\.]{0,61}[a-z0-9A-Z])?)?$`)
	return r.Match([]byte(label))
}

func DigestFromImageName(name string) (digest string) {
	if name != "" && strings.LastIndex(name, "@sha256:") != -1 {
		digest = strings.Split(name, "@sha256:")[1]
	}

	return
}
