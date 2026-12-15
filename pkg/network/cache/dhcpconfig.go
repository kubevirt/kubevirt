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

package cache

import (
	"fmt"
	"net"
	"path/filepath"

	"github.com/vishvananda/netlink"
)

// virtPrivateDir is the resolved, symlink-free form of util.VirtPrivateDir
// ("/var/run/kubevirt-private"): /var/run is a symlink to /run in the launcher
// container, so both name the same emptyDir (see rendervolumes.go, which mounts
// "/run/kubevirt-private/..."). Using it means path resolution does not have to
// traverse the /var/run symlink.
const virtPrivateDir = "/run/kubevirt-private"

// dhcpInterfaceCacheRoot is the virt-launcher container root as seen from the
// privileged virt-handler. It is an untrusted anchor: a less-privileged process in
// the launcher could plant symlinks under it, so writes and removals below it are
// resolved strictly no-follow.
func dhcpInterfaceCacheRoot(pid string) string {
	return fmt.Sprintf("/proc/%s/root", pid)
}

func dhcpConfigFileName(ifaceName string) string {
	return fmt.Sprintf("vif-cache-%s.json", ifaceName)
}

// ReadDHCPInterfaceCache reads the DHCP cache file from the launcher container root
// (/proc/<pid>/root). Unlike the write and delete paths, it uses plain,
// symlink-following access: the reader is the unprivileged DHCP server in
// virt-launcher, so following a symlink grants it nothing it could not already reach.
func ReadDHCPInterfaceCache(c cacheCreator, pid, ifaceName string) (*DHCPConfig, error) {
	cacheEntry, err := c.New(filepath.Join(dhcpInterfaceCacheRoot(pid), virtPrivateDir)).Entry(dhcpConfigFileName(ifaceName))
	if err != nil {
		return nil, err
	}
	cachedIface := &DHCPConfig{}
	_, err = cacheEntry.Read(cachedIface)
	return cachedIface, err
}

// WriteDHCPInterfaceCache writes the DHCP cache file into the launcher container
// root. It runs in privileged virt-handler against a root it does not control, so it
// goes through an AnchoredCache that resolves the path no-follow.
func WriteDHCPInterfaceCache(c anchoredCacheCreator, pid, ifaceName string, dhcpConfig *DHCPConfig) error {
	return c.NewAnchored(dhcpInterfaceCacheRoot(pid), virtPrivateDir).
		Entry(dhcpConfigFileName(ifaceName)).
		Write(dhcpConfig)
}

// DeleteDHCPInterfaceCache removes the DHCP cache file on interface hot-unplug. Like
// the write, it runs in privileged virt-handler and resolves the path no-follow.
func DeleteDHCPInterfaceCache(c anchoredCacheCreator, pid, ifaceName string) error {
	return c.NewAnchored(dhcpInterfaceCacheRoot(pid), virtPrivateDir).
		Entry(dhcpConfigFileName(ifaceName)).
		Delete()
}

type DHCPConfig struct {
	Name                string
	IP                  netlink.Addr
	IPv6                netlink.Addr
	MAC                 net.HardwareAddr
	AdvertisingIPAddr   net.IP
	AdvertisingIPv6Addr net.IP
	Routes              *[]netlink.Route
	Mtu                 uint16
	IPAMDisabled        bool
	Gateway             net.IP
	Subdomain           string
}

func (d DHCPConfig) String() string {
	return fmt.Sprintf(
		"DHCPConfig: { Name: %s, IPv4: %s, IPv6: %s, MAC: %s, AdvertisingIPAddr: %s, MTU: %d, Gateway: %s, IPAMDisabled: %t, Routes: %v}",
		d.Name,
		d.IP,
		d.IPv6,
		d.MAC,
		d.AdvertisingIPAddr,
		d.Mtu,
		d.Gateway,
		d.IPAMDisabled,
		d.Routes,
	)
}
