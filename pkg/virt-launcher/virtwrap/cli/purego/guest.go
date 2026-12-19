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

package purego

import (
	libvirt "github.com/vladikr/go-libvirt"

	"kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap/cli/lv"
)

func guestInfoFromParams(params []libvirt.Param) *lv.DomainGuestInfo {
	info := &lv.DomainGuestInfo{}
	userCount := indexedCount(params, "user.count")
	ifCount := indexedCount(params, "if.count")
	if userCount > 0 {
		info.Users = make([]lv.DomainGuestInfoUser, userCount)
	}
	if ifCount > 0 {
		info.Interfaces = make([]lv.DomainGuestInfoInterface, ifCount)
	}
	addrCounts := map[int]int{}
	for _, param := range params {
		if n, ok := indexOf(param.Field, "if.", ".addr.count"); ok {
			if count, ok := intParam(param.Value); ok && count > 0 {
				addrCounts[n] = count
			}
		}
	}
	for n, count := range addrCounts {
		info.Interfaces = grow(info.Interfaces, n)
		info.Interfaces[n].Addrs = make([]lv.DomainGuestInfoIPAddress, count)
	}

	for _, param := range params {
		applyGuestInfo(info, param)
	}
	return info
}

func applyGuestInfo(info *lv.DomainGuestInfo, param libvirt.Param) {
	switch param.Field {
	case "hostname":
		info.Hostname, info.HostnameSet = stringParam(param.Value)
		return
	case "os.id":
		setOS(info, func(os *lv.DomainGuestInfoOS) { os.ID, os.IDSet = stringParam(param.Value) })
		return
	case "os.name":
		setOS(info, func(os *lv.DomainGuestInfoOS) { os.Name, os.NameSet = stringParam(param.Value) })
		return
	case "os.pretty-name":
		setOS(info, func(os *lv.DomainGuestInfoOS) { os.PrettyName, os.PrettyNameSet = stringParam(param.Value) })
		return
	case "os.version":
		setOS(info, func(os *lv.DomainGuestInfoOS) { os.Version, os.VersionSet = stringParam(param.Value) })
		return
	case "os.version-id":
		setOS(info, func(os *lv.DomainGuestInfoOS) { os.VersionID, os.VersionIDSet = stringParam(param.Value) })
		return
	case "os.kernel-release":
		setOS(info, func(os *lv.DomainGuestInfoOS) { os.KernelRelease, os.KernelReleaseSet = stringParam(param.Value) })
		return
	case "os.kernel-version":
		setOS(info, func(os *lv.DomainGuestInfoOS) { os.KernelVersion, os.KernelVersionSet = stringParam(param.Value) })
		return
	case "os.machine":
		setOS(info, func(os *lv.DomainGuestInfoOS) { os.Machine, os.MachineSet = stringParam(param.Value) })
		return
	case "timezone.name":
		setTimeZone(info, func(zone *lv.DomainGuestInfoTimeZone) { zone.Name, zone.NameSet = stringParam(param.Value) })
		return
	case "timezone.offset":
		setTimeZone(info, func(zone *lv.DomainGuestInfoTimeZone) {
			if value, ok := intParam(param.Value); ok {
				zone.Offset, zone.OffsetSet = value, true
			}
		})
		return
	case "load.1m":
		setLoad(info, func(load *lv.DomainGuestInfoLoad) { load.Load1M, load.Load1MSet = floatParam(param.Value) })
		return
	case "load.5m":
		setLoad(info, func(load *lv.DomainGuestInfoLoad) { load.Load5M, load.Load5MSet = floatParam(param.Value) })
		return
	case "load.15m":
		setLoad(info, func(load *lv.DomainGuestInfoLoad) { load.Load15M, load.Load15MSet = floatParam(param.Value) })
		return
	}
	if n, ok := indexOf(param.Field, "user.", ".name"); ok {
		info.Users = grow(info.Users, n)
		info.Users[n].Name, info.Users[n].NameSet = stringParam(param.Value)
		return
	}
	if n, ok := indexOf(param.Field, "user.", ".domain"); ok {
		info.Users = grow(info.Users, n)
		info.Users[n].Domain, info.Users[n].DomainSet = stringParam(param.Value)
		return
	}
	if n, ok := indexOf(param.Field, "user.", ".login-time"); ok {
		info.Users = grow(info.Users, n)
		info.Users[n].LoginTime, info.Users[n].LoginTimeSet = uintParam(param.Value)
		return
	}
	if n, ok := indexOf(param.Field, "if.", ".name"); ok {
		info.Interfaces = grow(info.Interfaces, n)
		info.Interfaces[n].Name, info.Interfaces[n].NameSet = stringParam(param.Value)
		return
	}
	if n, ok := indexOf(param.Field, "if.", ".hwaddr"); ok {
		info.Interfaces = grow(info.Interfaces, n)
		info.Interfaces[n].Hwaddr, info.Interfaces[n].HwaddrSet = stringParam(param.Value)
		return
	}
	if iface, addr, ok := addressIndex(param.Field); ok {
		info.Interfaces = grow(info.Interfaces, iface)
		info.Interfaces[iface].Addrs = grow(info.Interfaces[iface].Addrs, addr)
		switch {
		case hasSuffix(param.Field, ".type"):
			info.Interfaces[iface].Addrs[addr].Type, info.Interfaces[iface].Addrs[addr].TypeSet = stringParam(param.Value)
		case hasSuffix(param.Field, ".addr"):
			info.Interfaces[iface].Addrs[addr].Addr, info.Interfaces[iface].Addrs[addr].AddrSet = stringParam(param.Value)
		case hasSuffix(param.Field, ".prefix"):
			if value, ok := intParam(param.Value); ok && value >= 0 {
				info.Interfaces[iface].Addrs[addr].Prefix = uint(value)
				info.Interfaces[iface].Addrs[addr].PrefixSet = true
			}
		}
	}
}

func addressIndex(field string) (int, int, bool) {
	prefix := "if."
	marker := ".addr."
	if len(field) < len(prefix)+len(marker) || field[:len(prefix)] != prefix {
		return 0, 0, false
	}
	rest := field[len(prefix):]
	ifaceText, after, ok := cut(rest, marker)
	if !ok {
		return 0, 0, false
	}
	addrText := after
	for _, suffix := range []string{
		".type",
		".addr",
		".prefix",
	} {
		if hasSuffix(addrText, suffix) {
			addrText = addrText[:len(addrText)-len(suffix)]
		}
	}
	iface, err1 := atoi(ifaceText)
	addr, err2 := atoi(addrText)
	if err1 != nil || err2 != nil {
		return 0, 0, false
	}
	return iface, addr, true
}

func hasSuffix(field, suffix string) bool {
	return len(field) >= len(suffix) && field[len(field)-len(suffix):] == suffix
}

func cut(value, sep string) (string, string, bool) {
	for i := 0; i+len(sep) <= len(value); i++ {
		if value[i:i+len(sep)] == sep {
			return value[:i], value[i+len(sep):], true
		}
	}
	return "", "", false
}

func atoi(value string) (int, error) {
	n := 0
	if value == "" {
		return 0, errSkip
	}
	for _, ch := range value {
		if ch < '0' || ch > '9' {
			return 0, errSkip
		}
		n = n*10 + int(ch-'0')
	}
	return n, nil
}

var errSkip = errorString("not a number")

type errorString string

func (e errorString) Error() string { return string(e) }

func setOS(info *lv.DomainGuestInfo, set func(*lv.DomainGuestInfoOS)) {
	if info.OS == nil {
		info.OS = &lv.DomainGuestInfoOS{}
	}
	set(info.OS)
}

func setTimeZone(info *lv.DomainGuestInfo, set func(*lv.DomainGuestInfoTimeZone)) {
	if info.TimeZone == nil {
		info.TimeZone = &lv.DomainGuestInfoTimeZone{}
	}
	set(info.TimeZone)
}

func setLoad(info *lv.DomainGuestInfo, set func(*lv.DomainGuestInfoLoad)) {
	if info.Load == nil {
		info.Load = &lv.DomainGuestInfoLoad{}
	}
	set(info.Load)
}

func launchSecurityFromParams(params []libvirt.Param) *lv.DomainLaunchSecurityParameters {
	info := &lv.DomainLaunchSecurityParameters{}
	for _, param := range params {
		switch param.Field {
		case "sev-measurement":
			info.SEVMeasurement, info.SEVMeasurementSet = stringParam(param.Value)
		case "sev-api-major":
			if value, ok := intParam(param.Value); ok && value >= 0 {
				info.SEVAPIMajor, info.SEVAPIMajorSet = uint(value), true
			}
		case "sev-api-minor":
			if value, ok := intParam(param.Value); ok && value >= 0 {
				info.SEVAPIMinor, info.SEVAPIMinorSet = uint(value), true
			}
		case "sev-build-id":
			if value, ok := intParam(param.Value); ok && value >= 0 {
				info.SEVBuildID, info.SEVBuildIDSet = uint(value), true
			}
		case "sev-policy":
			if value, ok := intParam(param.Value); ok && value >= 0 {
				info.SEVPolicy, info.SEVPolicySet = uint(value), true
			}
		case "sev-snp-policy":
			if value, ok := uintParam(param.Value); ok {
				info.SEVSNPPolicy, info.SEVSNPPolicySet = value, true
			}
		}
	}
	return info
}

func launchSecurityStateParams(params *lv.DomainLaunchSecurityStateParameters) []libvirt.Param {
	if params == nil {
		return nil
	}
	var out []libvirt.Param
	if params.SEVSecretHeaderSet {
		out = append(out, libvirt.Param{Field: "sev-secret-header", Value: params.SEVSecretHeader})
	}
	if params.SEVSecretSet {
		out = append(out, libvirt.Param{Field: "sev-secret", Value: params.SEVSecret})
	}
	if params.SEVSecretSetAddressSet {
		out = append(out, libvirt.Param{Field: "sev-secret-set-address", Value: uint64(params.SEVSecretSetAddress)})
	}
	return out
}
