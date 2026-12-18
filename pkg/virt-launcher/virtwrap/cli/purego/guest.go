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
	golibvirt "github.com/digitalocean/go-libvirt"
	"libvirt.org/go/libvirt"
)

func guestInfoFromParams(params []golibvirt.TypedParam) *libvirt.DomainGuestInfo {
	info := &libvirt.DomainGuestInfo{}
	userCount := indexedCount(params, golibvirt.DomainGuestInfoUserCount)
	ifCount := indexedCount(params, golibvirt.DomainGuestInfoIfCount)
	if userCount > 0 {
		info.Users = make([]libvirt.DomainGuestInfoUser, userCount)
	}
	if ifCount > 0 {
		info.Interfaces = make([]libvirt.DomainGuestInfoInterface, ifCount)
	}
	addrCounts := map[int]int{}
	for _, param := range params {
		if n, ok := indexOf(param.Field, golibvirt.DomainGuestInfoIfPrefix, golibvirt.DomainGuestInfoIfSuffixAddrCount); ok {
			if count, ok := intParam(param.Value); ok && count > 0 {
				addrCounts[n] = count
			}
		}
	}
	for n, count := range addrCounts {
		info.Interfaces = grow(info.Interfaces, n)
		info.Interfaces[n].Addrs = make([]libvirt.DomainGuestInfoIPAddress, count)
	}

	for _, param := range params {
		applyGuestInfo(info, param)
	}
	return info
}

func applyGuestInfo(info *libvirt.DomainGuestInfo, param golibvirt.TypedParam) {
	switch param.Field {
	case golibvirt.DomainGuestInfoHostnameHostname:
		info.Hostname, info.HostnameSet = stringParam(param.Value)
		return
	case golibvirt.DomainGuestInfoOsID:
		setOS(info, func(os *libvirt.DomainGuestInfoOS) { os.ID, os.IDSet = stringParam(param.Value) })
		return
	case golibvirt.DomainGuestInfoOsName:
		setOS(info, func(os *libvirt.DomainGuestInfoOS) { os.Name, os.NameSet = stringParam(param.Value) })
		return
	case golibvirt.DomainGuestInfoOsPrettyName:
		setOS(info, func(os *libvirt.DomainGuestInfoOS) { os.PrettyName, os.PrettyNameSet = stringParam(param.Value) })
		return
	case golibvirt.DomainGuestInfoOsVersion:
		setOS(info, func(os *libvirt.DomainGuestInfoOS) { os.Version, os.VersionSet = stringParam(param.Value) })
		return
	case golibvirt.DomainGuestInfoOsVersionID:
		setOS(info, func(os *libvirt.DomainGuestInfoOS) { os.VersionID, os.VersionIDSet = stringParam(param.Value) })
		return
	case golibvirt.DomainGuestInfoOsKernelRelease:
		setOS(info, func(os *libvirt.DomainGuestInfoOS) { os.KernelRelease, os.KernelReleaseSet = stringParam(param.Value) })
		return
	case golibvirt.DomainGuestInfoOsKernelVersion:
		setOS(info, func(os *libvirt.DomainGuestInfoOS) { os.KernelVersion, os.KernelVersionSet = stringParam(param.Value) })
		return
	case golibvirt.DomainGuestInfoOsMachine:
		setOS(info, func(os *libvirt.DomainGuestInfoOS) { os.Machine, os.MachineSet = stringParam(param.Value) })
		return
	case golibvirt.DomainGuestInfoTimezoneName:
		setTimeZone(info, func(zone *libvirt.DomainGuestInfoTimeZone) { zone.Name, zone.NameSet = stringParam(param.Value) })
		return
	case golibvirt.DomainGuestInfoTimezoneOffset:
		setTimeZone(info, func(zone *libvirt.DomainGuestInfoTimeZone) {
			if value, ok := intParam(param.Value); ok {
				zone.Offset, zone.OffsetSet = value, true
			}
		})
		return
	case golibvirt.DomainGuestInfoLoad1m:
		setLoad(info, func(load *libvirt.DomainGuestInfoLoad) { load.Load1M, load.Load1MSet = floatParam(param.Value) })
		return
	case golibvirt.DomainGuestInfoLoad5m:
		setLoad(info, func(load *libvirt.DomainGuestInfoLoad) { load.Load5M, load.Load5MSet = floatParam(param.Value) })
		return
	case golibvirt.DomainGuestInfoLoad15m:
		setLoad(info, func(load *libvirt.DomainGuestInfoLoad) { load.Load15M, load.Load15MSet = floatParam(param.Value) })
		return
	}
	if n, ok := indexOf(param.Field, golibvirt.DomainGuestInfoUserPrefix, golibvirt.DomainGuestInfoUserSuffixName); ok {
		info.Users = grow(info.Users, n)
		info.Users[n].Name, info.Users[n].NameSet = stringParam(param.Value)
		return
	}
	if n, ok := indexOf(param.Field, golibvirt.DomainGuestInfoUserPrefix, golibvirt.DomainGuestInfoUserSuffixDomain); ok {
		info.Users = grow(info.Users, n)
		info.Users[n].Domain, info.Users[n].DomainSet = stringParam(param.Value)
		return
	}
	if n, ok := indexOf(param.Field, golibvirt.DomainGuestInfoUserPrefix, golibvirt.DomainGuestInfoUserSuffixLoginTime); ok {
		info.Users = grow(info.Users, n)
		info.Users[n].LoginTime, info.Users[n].LoginTimeSet = uintParam(param.Value)
		return
	}
	if n, ok := indexOf(param.Field, golibvirt.DomainGuestInfoIfPrefix, golibvirt.DomainGuestInfoIfSuffixName); ok {
		info.Interfaces = grow(info.Interfaces, n)
		info.Interfaces[n].Name, info.Interfaces[n].NameSet = stringParam(param.Value)
		return
	}
	if n, ok := indexOf(param.Field, golibvirt.DomainGuestInfoIfPrefix, golibvirt.DomainGuestInfoIfSuffixHwaddr); ok {
		info.Interfaces = grow(info.Interfaces, n)
		info.Interfaces[n].Hwaddr, info.Interfaces[n].HwaddrSet = stringParam(param.Value)
		return
	}
	if iface, addr, ok := addressIndex(param.Field); ok {
		info.Interfaces = grow(info.Interfaces, iface)
		info.Interfaces[iface].Addrs = grow(info.Interfaces[iface].Addrs, addr)
		switch {
		case hasSuffix(param.Field, golibvirt.DomainGuestInfoIfSuffixAddrSuffixType):
			info.Interfaces[iface].Addrs[addr].Type, info.Interfaces[iface].Addrs[addr].TypeSet = stringParam(param.Value)
		case hasSuffix(param.Field, golibvirt.DomainGuestInfoIfSuffixAddrSuffixAddr):
			info.Interfaces[iface].Addrs[addr].Addr, info.Interfaces[iface].Addrs[addr].AddrSet = stringParam(param.Value)
		case hasSuffix(param.Field, golibvirt.DomainGuestInfoIfSuffixAddrSuffixPrefix):
			if value, ok := intParam(param.Value); ok && value >= 0 {
				info.Interfaces[iface].Addrs[addr].Prefix = uint(value)
				info.Interfaces[iface].Addrs[addr].PrefixSet = true
			}
		}
	}
}

func addressIndex(field string) (int, int, bool) {
	prefix := golibvirt.DomainGuestInfoIfPrefix
	marker := golibvirt.DomainGuestInfoIfSuffixAddrPrefix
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
		golibvirt.DomainGuestInfoIfSuffixAddrSuffixType,
		golibvirt.DomainGuestInfoIfSuffixAddrSuffixAddr,
		golibvirt.DomainGuestInfoIfSuffixAddrSuffixPrefix,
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

func setOS(info *libvirt.DomainGuestInfo, set func(*libvirt.DomainGuestInfoOS)) {
	if info.OS == nil {
		info.OS = &libvirt.DomainGuestInfoOS{}
	}
	set(info.OS)
}

func setTimeZone(info *libvirt.DomainGuestInfo, set func(*libvirt.DomainGuestInfoTimeZone)) {
	if info.TimeZone == nil {
		info.TimeZone = &libvirt.DomainGuestInfoTimeZone{}
	}
	set(info.TimeZone)
}

func setLoad(info *libvirt.DomainGuestInfo, set func(*libvirt.DomainGuestInfoLoad)) {
	if info.Load == nil {
		info.Load = &libvirt.DomainGuestInfoLoad{}
	}
	set(info.Load)
}

func launchSecurityFromParams(params []golibvirt.TypedParam) *libvirt.DomainLaunchSecurityParameters {
	info := &libvirt.DomainLaunchSecurityParameters{}
	for _, param := range params {
		switch param.Field {
		case golibvirt.DomainLaunchSecuritySevMeasurement:
			info.SEVMeasurement, info.SEVMeasurementSet = stringParam(param.Value)
		case golibvirt.DomainLaunchSecuritySevAPIMajor:
			if value, ok := intParam(param.Value); ok && value >= 0 {
				info.SEVAPIMajor, info.SEVAPIMajorSet = uint(value), true
			}
		case golibvirt.DomainLaunchSecuritySevAPIMinor:
			if value, ok := intParam(param.Value); ok && value >= 0 {
				info.SEVAPIMinor, info.SEVAPIMinorSet = uint(value), true
			}
		case golibvirt.DomainLaunchSecuritySevBuildID:
			if value, ok := intParam(param.Value); ok && value >= 0 {
				info.SEVBuildID, info.SEVBuildIDSet = uint(value), true
			}
		case golibvirt.DomainLaunchSecuritySevPolicy:
			if value, ok := intParam(param.Value); ok && value >= 0 {
				info.SEVPolicy, info.SEVPolicySet = uint(value), true
			}
		case golibvirt.DomainLaunchSecuritySevSnpPolicy:
			if value, ok := uintParam(param.Value); ok {
				info.SEVSNPPolicy, info.SEVSNPPolicySet = value, true
			}
		}
	}
	return info
}

func launchSecurityStateParams(params *libvirt.DomainLaunchSecurityStateParameters) []golibvirt.TypedParam {
	if params == nil {
		return nil
	}
	var out []golibvirt.TypedParam
	if params.SEVSecretHeaderSet {
		out = append(out, golibvirt.TypedParam{Field: golibvirt.DomainLaunchSecuritySevSecretHeader, Value: *golibvirt.NewTypedParamValueString(params.SEVSecretHeader)})
	}
	if params.SEVSecretSet {
		out = append(out, golibvirt.TypedParam{Field: golibvirt.DomainLaunchSecuritySevSecret, Value: *golibvirt.NewTypedParamValueString(params.SEVSecret)})
	}
	if params.SEVSecretSetAddressSet {
		out = append(out, golibvirt.TypedParam{Field: golibvirt.DomainLaunchSecuritySevSecretSetAddress, Value: *golibvirt.NewTypedParamValueUllong(params.SEVSecretSetAddress)})
	}
	return out
}
