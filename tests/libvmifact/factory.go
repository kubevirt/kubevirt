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

package libvmifact

import (
	"encoding/base64"
	"fmt"

	kvirtv1 "kubevirt.io/api/core/v1"

	"kubevirt.io/kubevirt/pkg/libvmi"
	libvmici "kubevirt.io/kubevirt/pkg/libvmi/cloudinit"
	"kubevirt.io/kubevirt/pkg/pointer"

	cd "kubevirt.io/kubevirt/tests/containerdisk"
)

const (
	windowsDiskName = "windows-disk"
	WindowsFirmware = "5d307ca9-b3ef-428c-8861-06e72d69f223"
	WindowsPVCName  = "disk-windows"
	FedoraMemory    = "544Mi"
)

// NewFedora instantiates a new Fedora based VMI configuration,
// building its extra properties based on the specified With* options.
// This image has tooling for the guest agent, stress, SR-IOV and more.
func NewFedora(opts ...libvmi.Option) *kvirtv1.VirtualMachineInstance {
	fedoraOptions := []libvmi.Option{
		libvmi.WithMemoryRequest(FedoraMemory),
		libvmi.WithRng(),
		libvmi.WithContainerDisk("disk0", cd.ContainerDiskFor(cd.ContainerDiskFedoraTestTooling)),
	}
	opts = append(fedoraOptions, opts...)
	return libvmi.New(opts...)
}

// NewFedoraKernel instantiates a new Fedora based VMI configuration with kernel boot,
// building its extra properties based on the specified With* options.
// This image has tooling for the guest agent, stress, SR-IOV and more.
func NewKernelBootFedora(opts ...libvmi.Option) *kvirtv1.VirtualMachineInstance {
	fedoraOptions := []libvmi.Option{
		libvmi.WithMemoryRequest(FedoraMemory),
		libvmi.WithRng(),
		libvmi.WithContainerDisk("disk0", cd.ContainerDiskFor(cd.KernelBootFedora)),
	}
	opts = append(fedoraOptions, opts...)

	// fedora cloud 45
	const rootUUID = "89f8a76e-bfd7-4e60-89f8-b1769a33429a"
	kernelBootOptions := []libvmi.Option{
		libvmi.WithKernelBoot(
			cd.ContainerDiskFor(cd.KernelBootFedora),
			"/boot/vmlinuz",
			"/boot/initramfs",
			// NOTE: may need to provide root UUID for fedora 44 fs to mount properly
			fmt.Sprintf("console=ttyS0 rootflags=subvol=root root=UUID=%s", rootUUID),
		),
	}
	opts = append(opts, kernelBootOptions...)

	return libvmi.New(opts...)
}

// NewCirros instantiates a new CirrOS based VMI configuration.
//
// Deprecated: Use NewAlpine or NewAlpineWithTestTooling instead.
// CirrOS is not available on s390x and is being removed from the test suite.
// See https://github.com/kubevirt/kubevirt/issues/15043
func NewCirros(opts ...libvmi.Option) *kvirtv1.VirtualMachineInstance {
	cirrosOpts := []libvmi.Option{
		libvmi.WithContainerDisk("disk0", cd.ContainerDiskFor(cd.ContainerDiskCirros)),
		libvmi.WithMemoryRequest(cirrosMemory()),
	}
	cirrosOpts = append(cirrosOpts, opts...)
	vmi := libvmi.New(cirrosOpts...)

	// Supplied with no user data, Cirros image takes 230s to allow login
	if libvmi.GetCloudInitVolume(vmi) == nil {
		withNonEmptyUserData := libvmi.WithCloudInitNoCloud(WithDummyCloudForFastBoot())
		withNonEmptyUserData(vmi)
	}
	return vmi
}

// NewAlpine instantiates a new Alpine based VMI configuration
func NewAlpine(opts ...libvmi.Option) *kvirtv1.VirtualMachineInstance {
	alpineMemory := cirrosMemory
	alpineOpts := []libvmi.Option{
		libvmi.WithContainerDisk("disk0", cd.ContainerDiskFor(cd.ContainerDiskAlpine)),
		libvmi.WithMemoryRequest(alpineMemory()),
		libvmi.WithRng(),
	}
	alpineOpts = append(alpineOpts, opts...)
	return libvmi.New(alpineOpts...)
}

func NewAlpineWithTestTooling(opts ...libvmi.Option) *kvirtv1.VirtualMachineInstance {
	alpineMemory := cirrosMemory
	alpineOpts := []libvmi.Option{
		libvmi.WithContainerDisk("disk0", cd.ContainerDiskFor(cd.ContainerDiskAlpineTestTooling)),
		libvmi.WithMemoryRequest(alpineMemory()),
		libvmi.WithRng(),
	}
	alpineOpts = append(alpineOpts, opts...)
	vmi := libvmi.New(alpineOpts...)

	// Supplied with no user data, AlpimeWithTestTooling image takes more than 200s to allow login
	if libvmi.GetCloudInitVolume(vmi) == nil {
		withNonEmptyUserData := libvmi.WithCloudInitNoCloud(WithDummyCloudForFastBoot())
		withNonEmptyUserData(vmi)
	}
	return vmi
}

func NewGuestless(opts ...libvmi.Option) *kvirtv1.VirtualMachineInstance {
	if isS390X() {
		// On s390x, VMs require an IPL source to start; they cannot be launched
		// completely "guestless". We use KernelBoot with a minimal kernel image.
		kernelBootOpts := []libvmi.Option{
			libvmi.WithKernelBoot(
				cd.ContainerDiskFor(cd.KernelBootS390xGuestless),
				"/boot/kernel",
				"",
				"",
			),
			libvmi.WithMemoryRequest("16Mi"),
		}
		kernelBootOpts = append(kernelBootOpts, opts...)
		return libvmi.New(kernelBootOpts...)
	}
	opts = append(
		[]libvmi.Option{libvmi.WithMemoryRequest(qemuMinimumMemory())},
		opts...,
	)
	return libvmi.New(opts...)
}

func qemuMinimumMemory() string {
	if isARM64() {
		// required to start qemu on ARM with UEFI firmware
		// https://github.com/kubevirt/kubevirt/pull/11366#issuecomment-1970247448
		const armMinimalBootableMemory = "128Mi"
		return armMinimalBootableMemory
	}
	return "1Mi"
}

func cirrosMemory() string {
	if isARM64() {
		return "256Mi"
	}
	return "128Mi"
}

func NewWindows(opts ...libvmi.Option) *kvirtv1.VirtualMachineInstance {
	const cpuCount = 2
	const featureSpinlocks = 8191
	windowsOpts := []libvmi.Option{
		libvmi.WithTerminationGracePeriod(0),
		libvmi.WithCPUCount(cpuCount, cpuCount, cpuCount),
		libvmi.WithMemoryRequest("2048Mi"),
		libvmi.WithEphemeralPersistentVolumeClaim(windowsDiskName, WindowsPVCName),
		libvmi.WithPanicDevice(kvirtv1.Hyperv),
	}

	windowsOpts = append(windowsOpts, opts...)
	vmi := libvmi.New(windowsOpts...)

	vmi.Spec.Domain.Features = &kvirtv1.Features{
		ACPI: kvirtv1.FeatureState{},
		APIC: &kvirtv1.FeatureAPIC{},
		Hyperv: &kvirtv1.FeatureHyperv{
			Relaxed:    &kvirtv1.FeatureState{},
			SyNICTimer: &kvirtv1.SyNICTimer{Direct: &kvirtv1.FeatureState{}},
			VAPIC:      &kvirtv1.FeatureState{},
			Spinlocks:  &kvirtv1.FeatureSpinlocks{Retries: pointer.P(uint32(featureSpinlocks))},
		},
	}
	vmi.Spec.Domain.Clock = &kvirtv1.Clock{
		ClockOffset: kvirtv1.ClockOffset{UTC: &kvirtv1.ClockOffsetUTC{}},
		Timer: &kvirtv1.Timer{
			HPET:   &kvirtv1.HPETTimer{Enabled: pointer.P(false)},
			PIT:    &kvirtv1.PITTimer{TickPolicy: kvirtv1.PITTickPolicyDelay},
			RTC:    &kvirtv1.RTCTimer{TickPolicy: kvirtv1.RTCTickPolicyCatchup},
			Hyperv: &kvirtv1.HypervTimer{},
		},
	}
	vmi.Spec.Domain.Firmware = &kvirtv1.Firmware{UUID: WindowsFirmware}
	return vmi
}

func WithDummyCloudForFastBoot() libvmici.NoCloudOption {
	return func(source *kvirtv1.CloudInitNoCloudSource) {
		source.UserDataBase64 = base64.StdEncoding.EncodeToString([]byte("#!/bin/bash\necho 'hello'\n"))
	}
}

func WithDummyConfigDriveCloudForFastBoot() libvmici.ConfigDriveOption {
	return func(source *kvirtv1.CloudInitConfigDriveSource) {
		source.UserData = "#!/bin/bash\necho 'hello'\n"
	}
}
