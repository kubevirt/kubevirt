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

package nodelabeller

import (
	"fmt"
	"os"
	"unsafe"

	"golang.org/x/sys/unix"
	"kubevirt.io/client-go/log"

	util "kubevirt.io/kubevirt/pkg/virt-handler/node-labeller/util"
)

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
	HV_X64_MSR_RESET                   = 0x40000003
	HV_X64_MSR_VP_INDEX                = 0x40000002
	HV_X64_MSR_VP_RUNTIME              = 0x40000010
	HV_X64_MSR_SCONTROL                = 0x40000080
	HV_X64_MSR_STIMER0_CONFIG          = 0x400000B0
	HV_X64_MSR_TSC_FREQUENCY           = 0x40000022
	HV_X64_MSR_REENLIGHTENMENT_CONTROL = 0x40000106
)

type capability struct {
	Name      string
	Extension uintptr
	MSR       int
}

var CapsDesc = []capability{
	{
		Extension: kvmCapHyperv,
		Name:      "base",
	},
	{
		Extension: kvmCapHypervTime,
		Name:      "time",
	},
	{
		Extension: kvmCapHypervVpIndex,
		MSR:       HV_X64_MSR_VP_INDEX,
		Name:      "vpindex",
	},
	{
		Extension: kvmCapHypervTlbflush,
		Name:      "tlbflush",
	},
	{
		Extension: kvmCapHypervSendIPI,
		Name:      "ipi",
	},
	{
		Extension: kvmCapHypervSynic,
		MSR:       HV_X64_MSR_SCONTROL,
		Name:      "synic",
	},
	{
		Extension: kvmCapHypervSynic2,
		MSR:       HV_X64_MSR_SCONTROL,
		Name:      "synic2",
	},
	{
		MSR:  HV_X64_MSR_TSC_FREQUENCY,
		Name: "frequencies",
	},
	{
		MSR:  HV_X64_MSR_RESET,
		Name: "reset",
	},
	{
		MSR:  HV_X64_MSR_VP_RUNTIME,
		Name: "runtime",
	},
	{
		MSR:  HV_X64_MSR_STIMER0_CONFIG,
		Name: "synictimer",
	},
	{
		MSR:  HV_X64_MSR_REENLIGHTENMENT_CONTROL,
		Name: "reenlightenment",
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
	for _, capb := range CapsDesc {
		shouldExpose := false
		if capb.MSR != 0 {
			_, isEnabled := supportedMSRS[uint32(capb.MSR)]
			shouldExpose = isEnabled
		}
		if capb.Extension != 0 {
			res := hasCapExtension(fd, capb.Extension)
			shouldExpose = res
		}

		if shouldExpose {
			exposedCaps = append(exposedCaps, capb.Name)
		}
	}
	return exposedCaps

}

func getCapLabels() []string {
	devkvm, err := os.OpenFile(util.KVMPath, os.O_RDWR, 0)
	if err != nil {
		log.DefaultLogger().Errorf("failed to open %s: %v", util.KVMPath, err)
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
