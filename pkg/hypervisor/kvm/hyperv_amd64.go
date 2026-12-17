//go:build amd64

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

package kvm

import (
	"fmt"
	"os"
	"unsafe"

	"golang.org/x/sys/unix"
	"kubevirt.io/client-go/log"

	"kubevirt.io/kubevirt/pkg/hypervisor/common"
)

const kvmDevicePath = "/dev/kvm"

// Linux KVM UAPI (include/uapi/linux/kvm.h), with amd64 ioctl encodings.
const (
	kvmGetMSRIndexList   = 0xc004ae02 // KVM_GET_MSR_INDEX_LIST: _IOWR(0xae, 0x02, 4-byte header)
	kvmCheckExtension    = 0xae03     // KVM_CHECK_EXTENSION: _IO(0xae, 0x03)
	kvmCapHyperv         = 44         // KVM_CAP_HYPERV
	kvmCapHypervTime     = 96         // KVM_CAP_HYPERV_TIME
	kvmCapHypervVpIndex  = 149        // KVM_CAP_HYPERV_VP_INDEX
	kvmCapHypervTlbflush = 155        // KVM_CAP_HYPERV_TLBFLUSH
	kvmCapHypervSendIPI  = 161        // KVM_CAP_HYPERV_SEND_IPI
	kvmCapHypervSynic    = 123        // KVM_CAP_HYPERV_SYNIC
	kvmCapHypervSynic2   = 148        // KVM_CAP_HYPERV_SYNIC2
)

const (
	hvMSRReset                  = 0x40000003
	hvMSRVPIndex                = 0x40000002
	hvMSRVPRuntime              = 0x40000010
	hvMSRSControl               = 0x40000080
	hvMSRSTimer0Config          = 0x400000B0
	hvMSRTSCFrequency           = 0x40000022
	hvMSRReenlightenmentControl = 0x40000106
)

type capability struct {
	Name      string
	Extension uintptr
	MSR       uint32
}

var capsDesc = []capability{
	{
		Extension: kvmCapHyperv,
		Name:      common.HypervFeatureBase,
	},
	{
		Extension: kvmCapHypervTime,
		Name:      common.HypervFeatureTime,
	},
	{
		Extension: kvmCapHypervVpIndex,
		MSR:       hvMSRVPIndex,
		Name:      common.HypervFeatureVPIndex,
	},
	{
		Extension: kvmCapHypervTlbflush,
		Name:      common.HypervFeatureTLBFlush,
	},
	{
		Extension: kvmCapHypervSendIPI,
		Name:      common.HypervFeatureIPI,
	},
	{
		Extension: kvmCapHypervSynic,
		MSR:       hvMSRSControl,
		Name:      common.HypervFeatureSynIC,
	},
	{
		Extension: kvmCapHypervSynic2,
		MSR:       hvMSRSControl,
		Name:      common.HypervFeatureSynIC2,
	},
	{
		MSR:  hvMSRTSCFrequency,
		Name: common.HypervFeatureFrequencies,
	},
	{
		MSR:  hvMSRReset,
		Name: common.HypervFeatureReset,
	},
	{
		MSR:  hvMSRVPRuntime,
		Name: common.HypervFeatureRuntime,
	},
	{
		MSR:  hvMSRSTimer0Config,
		Name: common.HypervFeatureSynICTimer,
	},
	{
		MSR:  hvMSRReenlightenmentControl,
		Name: common.HypervFeatureReenlightenment,
	},
}

func availableMSRs(getMSRIndexList func([]uint32) error) ([]uint32, error) {
	// struct kvm_msr_list is a u32 count followed by that many u32 indices.
	header := [1]uint32{}
	if err := getMSRIndexList(header[:]); err != nil && err != unix.E2BIG {
		return nil, err
	}

	msrList := make([]uint32, 1+int(header[0]))
	msrList[0] = header[0]
	if err := getMSRIndexList(msrList); err != nil {
		return nil, err
	}

	if msrList[0] > header[0] {
		return nil, fmt.Errorf("KVM returned %d MSRs, exceeding the buffer capacity of %d", msrList[0], header[0])
	}
	return msrList[1 : 1+int(msrList[0])], nil
}

func readMSRIndexList(fd uintptr, msrList []uint32) error {
	_, _, errno := unix.Syscall(unix.SYS_IOCTL, fd, kvmGetMSRIndexList, uintptr(unsafe.Pointer(&msrList[0])))
	if errno != 0 {
		return errno
	}
	return nil
}

func hasCapExtension(fd uintptr, extension uintptr) bool {
	res, _, errno := unix.Syscall(unix.SYS_IOCTL, fd, kvmCheckExtension, extension)
	if errno != 0 {
		log.DefaultLogger().Errorf("failed to check KVM capability %d: %v", extension, errno)
		return false
	}
	return res > 0
}

func populateCaps(fd uintptr) (map[uint32]bool, error) {
	msrs, err := availableMSRs(func(msrList []uint32) error {
		return readMSRIndexList(fd, msrList)
	})
	if err != nil {
		return nil, err
	}

	supportedMSRS := make(map[uint32]bool)
	for _, kvmMsr := range msrs {
		supportedMSRS[kvmMsr] = true
	}
	return supportedMSRS, nil
}

func exposeCapabilities(fd uintptr, supportedMSRS map[uint32]bool) []string {
	exposedCaps := []string{}
	for _, capb := range capsDesc {
		shouldExpose := false
		if capb.MSR != 0 {
			shouldExpose = supportedMSRS[capb.MSR]
		}
		if capb.Extension != 0 {
			// The extension check takes precedence when a feature has both signals.
			shouldExpose = hasCapExtension(fd, capb.Extension)
		}

		if shouldExpose {
			exposedCaps = append(exposedCaps, capb.Name)
		}
	}
	return exposedCaps
}

func getHypervFeatures() []string {
	devkvm, err := os.OpenFile(kvmDevicePath, os.O_RDWR, 0)
	if err != nil {
		log.DefaultLogger().Errorf("failed to open %s: %v", kvmDevicePath, err)
		return nil
	}
	defer devkvm.Close()

	fd := devkvm.Fd()

	supportedMSRS, err := populateCaps(fd)
	if err != nil {
		log.DefaultLogger().Errorf("failed to get KVM MSR index list: %v", err)
		return nil
	}

	return exposeCapabilities(fd, supportedMSRS)
}
