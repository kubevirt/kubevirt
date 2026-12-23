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

// Package metadata classifies the labels and annotations of a VirtualMachine
// template by how a change reaches a running VirtualMachineInstance and its
// virt-launcher pod. The same rules are used when a virt-launcher pod is
// rendered and when a running VMI is kept in sync with its VM template.
package metadata

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	k8sv1 "k8s.io/api/core/v1"

	v1 "kubevirt.io/api/core/v1"

	"kubevirt.io/kubevirt/pkg/network/istio"
	"kubevirt.io/kubevirt/pkg/network/vmispec"
)

// Class says how a change of a VirtualMachine template label or annotation
// reaches a running VMI.
type Class int

const (
	// InPlace metadata is ordinary metadata. It can be updated on a running VMI
	// and its virt-launcher pod.
	InPlace Class = iota
	// LiveMigration metadata is render-affecting: it changes how the
	// virt-launcher pod is rendered, so it cannot reliably be applied to a
	// running pod. It takes effect on a newly rendered pod, for example the
	// target pod of a live migration.
	LiveMigration
	// BootOnly metadata is only read when the VM starts. A change takes effect
	// when the VM is started again.
	BootOnly
	// Protected metadata is owned by KubeVirt, Kubernetes, the platform or a
	// network integration. It is never reconciled from the VM template on a
	// running VMI.
	Protected
)

func (c Class) String() string {
	switch c {
	case InPlace:
		return "InPlace"
	case LiveMigration:
		return "LiveMigration"
	case BootOnly:
		return "BootOnly"
	case Protected:
		return "Protected"
	}
	return "Unknown"
}

// Labels that change the environment of the rendered virt-launcher pod.
const (
	LogVerbosityLabel       = "logVerbosity"
	DebugLogsLabel          = "debugLogs"
	VirtiofsdDebugLogsLabel = "virtiofsdDebugLogs"
)

const (
	// istioDomain holds the keys that configure the Istio sidecar injection of the pod, or that the
	// injector or KubeVirt write onto the injected pod. They are never changed on a running pod.
	istioDomain      = "istio.io"
	prometheusPrefix = "prometheus.io/"
)

// protectedPrefixes lists key prefixes owned by KubeVirt, including the label
// that grants KubeVirt components access in the KubeVirt network policies, or
// by the KubeVirt velero integration.
var protectedPrefixes = []string{
	"kubevirt.io/",
	"vmi.kubevirt.io/",
	"pr.kubevirt.io/",
	"snapshot.kubevirt.io/",
	"restore.kubevirt.io/",
	"backup.kubevirt.io/",
	"cdi.kubevirt.io/",
	"instancetype.kubevirt.io/",
	"migrations.kubevirt.io/",
	"virtualmachinepreset.kubevirt.io/",
	"virtualmachineinstancepresets.admission.kubevirt.io/",
	"synchronization.kubevirt.io/",
	"alpha.kubevirt.io/",
	"np.kubevirt.io/",
	"pre.hook.backup.velero.io/",
	"post.hook.backup.velero.io/",
}

// protectedKeys lists exact keys owned by KubeVirt.
var protectedKeys = map[string]struct{}{
	v1.AppLabel:                          {},
	v1.DeprecatedVirtualMachineNameLabel: {},
}

// protectedDomains lists key domains, including their subdomains, that are
// reserved for Kubernetes, the platform and network integrations. Those
// components write metadata onto pods that KubeVirt must keep.
var protectedDomains = []string{
	"kubernetes.io",
	"k8s.io",
	"x-k8s.io",
	"openshift.io",
	"cncf.io",
	"multus-cni.io",
	"ovn.org",
	"projectcalico.org",
	"cilium.io",
}

// userDomains lists domains inside protectedDomains that are meant for users.
var userDomains = []string{
	"app.kubernetes.io",
}

// renderAffectingLabels lists labels that change how the virt-launcher pod is
// rendered.
var renderAffectingLabels = map[string]struct{}{
	LogVerbosityLabel:       {},
	DebugLogsLabel:          {},
	VirtiofsdDebugLogsLabel: {},
}

// renderAffectingAnnotations lists annotations rendered into virt-launcher
// arguments.
var renderAffectingAnnotations = map[string]struct{}{
	v1.CustomLibvirtLogFiltersAnnotation: {},
}

// renderAffectingAnnotationPrefixes lists annotation prefixes that change how
// the virt-launcher pod is rendered. Keys with these prefixes are rendered into
// virt-launcher arguments or read by Kubernetes when the pod is created.
var renderAffectingAnnotationPrefixes = []string{
	v1.KeepLauncherAfterFailureAnnotation,
	k8sv1.DeprecatedAppArmorBetaContainerAnnotationKeyPrefix,
}

// bootOnlyAnnotations lists annotations that are only read when the domain is
// defined or the VMI is created. The domain of a migration target is defined
// from the source domain, so they cannot take effect by a live migration.
var bootOnlyAnnotations = map[string]struct{}{
	v1.PlacePCIDevicesOnRootComplex:              {},
	v1.DisablePCIHole64:                          {},
	v1.MergeableMemory:                           {},
	v1.MemfdMemoryBackend:                        {},
	v1.FreePageReportingDisabledAnnotation:       {},
	v1.IgnitionAnnotation:                        {},
	v1.ImageVolumeSkipDigestResolutionAnnotation: {},
}

// bootOnlyAnnotationPrefixes lists annotation prefixes read by hook sidecars
// when the domain is defined.
var bootOnlyAnnotationPrefixes = []string{
	"hooks.kubevirt.io/",
	"smbios.vm.kubevirt.io/",
	"diskimage.vm.kubevirt.io/",
}

// startupFilteredPrefixes lists the annotation prefixes that are not copied
// from a VMI to its virt-launcher pod at all.
var startupFilteredPrefixes = []string{
	"kubectl.kubernetes.io",
	"kubevirt.io/storage-observed-api-version",
	"kubevirt.io/latest-observed-api-version",
}

// LabelClass returns the class of a VM template label.
func LabelClass(key string) Class {
	if _, ok := renderAffectingLabels[key]; ok {
		return LiveMigration
	}
	if isIstioKey(key) {
		return LiveMigration
	}
	if isProtected(key) {
		return Protected
	}
	return InPlace
}

// annotationClass returns the class of a VM template annotation, without the
// adjustments that depend on the VMI.
func annotationClass(key string) Class {
	if _, ok := renderAffectingAnnotations[key]; ok {
		return LiveMigration
	}
	if hasAnyPrefix(key, renderAffectingAnnotationPrefixes) {
		return LiveMigration
	}
	if _, ok := bootOnlyAnnotations[key]; ok {
		return BootOnly
	}
	if hasAnyPrefix(key, bootOnlyAnnotationPrefixes) {
		return BootOnly
	}
	if isIstioKey(key) {
		return LiveMigration
	}
	if isProtected(key) {
		return Protected
	}
	return InPlace
}

// AnnotationClassForVMI returns the class of a VM template annotation for the
// given VMI:
//   - The Istio sidecar injection annotation also changes how virt-handler
//     configures masquerade networking for a newly rendered pod. With passt or a
//     network binding plugin on the pod network it is rendered into the domain,
//     which a migration target takes from the source, so it is boot-only.
//   - With Istio sidecar injection, the injector rewrites the Prometheus scrape
//     annotations on the pod, so they are render-affecting.
func AnnotationClassForVMI(key string, vmi *v1.VirtualMachineInstance) Class {
	switch {
	case key == istio.InjectSidecarAnnotation && podNetworkBindingRendersIstio(vmi):
		return BootOnly
	case strings.HasPrefix(key, prometheusPrefix) && istio.ProxyInjectionEnabled(vmi):
		return LiveMigration
	}
	return annotationClass(key)
}

// podNetworkBindingRendersIstio reports whether the pod network interface of
// the VMI uses a binding that renders the Istio sidecar injection setting into
// the domain.
func podNetworkBindingRendersIstio(vmi *v1.VirtualMachineInstance) bool {
	podNetwork := vmispec.LookupPodNetwork(vmi.Spec.Networks)
	if podNetwork == nil {
		return false
	}
	iface := vmispec.LookupInterfaceByName(vmi.Spec.Domain.Devices.Interfaces, podNetwork.Name)
	return iface != nil && (iface.PasstBinding != nil || iface.Binding != nil)
}

// isProtected reports whether a key is owned by KubeVirt, Kubernetes, the
// platform or a network integration.
func isProtected(key string) bool {
	if _, ok := protectedKeys[key]; ok {
		return true
	}
	if hasAnyPrefix(key, protectedPrefixes) {
		return true
	}
	domain, _, found := strings.Cut(key, "/")
	if !found || slices.Contains(userDomains, domain) {
		return false
	}
	return slices.ContainsFunc(protectedDomains, func(protectedDomain string) bool {
		return inDomain(domain, protectedDomain)
	})
}

// isIstioKey reports whether the key belongs to the istio.io domain or one of
// its subdomains.
func isIstioKey(key string) bool {
	domain, _, found := strings.Cut(key, "/")
	return found && inDomain(domain, istioDomain)
}

func inDomain(domain, parent string) bool {
	return domain == parent || strings.HasSuffix(domain, "."+parent)
}

func hasAnyPrefix(key string, prefixes []string) bool {
	return slices.ContainsFunc(prefixes, func(prefix string) bool {
		return strings.HasPrefix(key, prefix)
	})
}

// LabelScope returns a function that accepts the labels whose class is accepted.
func LabelScope(accept func(Class) bool) func(string) bool {
	return func(key string) bool {
		return accept(LabelClass(key))
	}
}

// AnnotationScope returns a function that accepts the annotations whose class for the VMI is
// accepted.
func AnnotationScope(vmi *v1.VirtualMachineInstance, accept func(Class) bool) func(string) bool {
	return func(key string) bool {
		return accept(AnnotationClassForVMI(key, vmi))
	}
}

// StartupPodAnnotationAllowed reports whether a VMI annotation is copied to the
// virt-launcher pod when the pod is rendered.
func StartupPodAnnotationAllowed(key string) bool {
	return !hasAnyPrefix(key, startupFilteredPrefixes)
}

// Reconcile returns a copy of current in which the keys accepted by inScope
// match desired: keys of desired are set, and keys missing from desired are
// removed, whoever added them. Keys outside the scope are kept as they are.
func Reconcile(desired, current map[string]string, inScope func(string) bool) map[string]string {
	next := maps.Clone(current)
	if next == nil {
		next = map[string]string{}
	}
	for key := range current {
		if _, isDesired := desired[key]; !isDesired && inScope(key) {
			delete(next, key)
		}
	}
	for key, value := range desired {
		if inScope(key) {
			next[key] = value
		}
	}
	return next
}

// Differs reports whether the keys accepted by inScope differ between desired
// and current.
func Differs(desired, current map[string]string, inScope func(string) bool) bool {
	return !maps.Equal(Reconcile(desired, current, inScope), current)
}

// ChangedSinceStart reports whether a key accepted by inScope has a desired value that differs both
// from the value the VMI was started with and from its current value. Keys that are neither desired
// nor were present at start, for example keys that someone else added to the VMI, are not considered.
func ChangedSinceStart(desired, started, current map[string]string, inScope func(string) bool) bool {
	differ := func(a, b map[string]string, key string) bool {
		aValue, inA := a[key]
		bValue, inB := b[key]
		return inA != inB || aValue != bValue
	}
	changed := func(key string) bool {
		return inScope(key) && differ(desired, started, key) && differ(desired, current, key)
	}
	for key := range desired {
		if changed(key) {
			return true
		}
	}
	for key := range started {
		if changed(key) {
			return true
		}
	}
	return false
}

// MirrorKeys copies the listed keys from source to target, and removes the
// listed keys from target when source does not have them.
func MirrorKeys(keys []string, source, target map[string]string) {
	for _, key := range keys {
		if value, exists := source[key]; exists {
			target[key] = value
		} else {
			delete(target, key)
		}
	}
}

// RenderAffectingMetadataAnnotation is set on every virt-launcher pod. It lists the render-affecting
// labels and annotations of the VMI the pod was rendered from.
const RenderAffectingMetadataAnnotation = "kubevirt.io/render-affecting-metadata"

// RenderedInputs are the render-affecting labels and annotations of a VMI.
type RenderedInputs struct {
	Labels      map[string]string `json:"labels,omitempty"`
	Annotations map[string]string `json:"annotations,omitempty"`
}

// RenderedInputsOf returns the render-affecting labels and annotations of the VMI.
func RenderedInputsOf(vmi *v1.VirtualMachineInstance) RenderedInputs {
	return renderAffecting(vmi.Labels, vmi.Annotations, vmi)
}

// renderAffecting returns the render-affecting entries of the labels and annotations, classified for
// the VMI.
func renderAffecting(labels, annotations map[string]string, vmi *v1.VirtualMachineInstance) RenderedInputs {
	isLiveMigration := func(class Class) bool { return class == LiveMigration }
	return RenderedInputs{
		Labels:      pick(labels, LabelScope(isLiveMigration)),
		Annotations: pick(annotations, AnnotationScope(vmi, isLiveMigration)),
	}
}

// Encode returns the value of RenderAffectingMetadataAnnotation for the inputs.
func (r RenderedInputs) Encode() string {
	// Marshaling string maps cannot fail. Map keys are sorted, so equal inputs give equal values.
	encoded, _ := json.Marshal(r)
	return string(encoded)
}

// Equal reports whether both inputs have the same labels and annotations.
func (r RenderedInputs) Equal(other RenderedInputs) bool {
	return maps.Equal(r.Labels, other.Labels) && maps.Equal(r.Annotations, other.Annotations)
}

// withoutIstio returns the inputs without the keys that the Istio sidecar injector may change on a pod.
func (r RenderedInputs) withoutIstio() RenderedInputs {
	notIstio := func(key string) bool {
		return !isIstioKey(key) && !strings.HasPrefix(key, prometheusPrefix)
	}
	return RenderedInputs{Labels: pick(r.Labels, notIstio), Annotations: pick(r.Annotations, notIstio)}
}

// PodRenderedInputs returns the render-affecting labels and annotations that the virt-launcher pod was
// rendered with. It reports false when the pod does not list them because an earlier version of
// KubeVirt rendered it.
func PodRenderedInputs(pod *k8sv1.Pod) (RenderedInputs, bool, error) {
	encoded, exists := pod.Annotations[RenderAffectingMetadataAnnotation]
	if !exists {
		return RenderedInputs{}, false, nil
	}
	var inputs RenderedInputs
	if err := json.Unmarshal([]byte(encoded), &inputs); err != nil {
		return RenderedInputs{}, true, fmt.Errorf("unable to decode %s: %w", RenderAffectingMetadataAnnotation, err)
	}
	return inputs, true, nil
}

// RenderedInputsChanged reports whether the render-affecting labels and annotations of the VMI differ
// from the ones the virt-launcher pod was rendered with. A pod rendered by an earlier version of
// KubeVirt does not list them, so its own labels and annotations are compared instead, without the
// keys that the Istio sidecar injector may change.
func RenderedInputsChanged(vmi *v1.VirtualMachineInstance, pod *k8sv1.Pod) (bool, error) {
	rendered, listed, err := PodRenderedInputs(pod)
	if err != nil {
		return false, err
	}
	desired := RenderedInputsOf(vmi)
	if listed {
		return !desired.Equal(rendered), nil
	}
	rendered = renderAffecting(pod.Labels, pod.Annotations, vmi)
	return !desired.withoutIstio().Equal(rendered.withoutIstio()), nil
}

// pick returns the entries of m whose keys are accepted, or nil if there are none.
func pick(m map[string]string, accept func(string) bool) map[string]string {
	var picked map[string]string
	for key, value := range m {
		if accept(key) {
			if picked == nil {
				picked = map[string]string{}
			}
			picked[key] = value
		}
	}
	return picked
}
