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

type DHCPInterfaceCache struct {
	cache *Cache
}

// dhcpInterfaceCacheRoot is the virt-launcher container root as seen from the
// privileged virt-handler. It is an untrusted anchor: a less-privileged process in
// the launcher could plant symlinks under it, so writes and removals below it are
// resolved strictly no-follow.
func dhcpInterfaceCacheRoot(pid string) string {
	return fmt.Sprintf("/proc/%s/root", pid)
}

// virtPrivateDir is the resolved, symlink-free form of util.VirtPrivateDir
// ("/var/run/kubevirt-private"): /var/run is a symlink to /run in the launcher
// container, so both name the same emptyDir. Using it means no-follow resolution
// does not have to traverse the /var/run symlink.
const virtPrivateDir = "/run/kubevirt-private"

func ReadDHCPInterfaceCache(c cacheCreator, pid, ifaceName string) (*DHCPConfig, error) {
	dhcpCache, err := newReadonlyDHCPInterfaceCache(c, pid).IfaceEntry(ifaceName)
	if err != nil {
		return nil, err
	}
	return dhcpCache.Read()
}

func WriteDHCPInterfaceCache(c anchoredCacheCreator, pid, ifaceName string, dhcpConfig *DHCPConfig) error {
	dhcpCache, err := newWritableDHCPInterfaceCache(c, pid).IfaceEntry(ifaceName)
	if err != nil {
		return err
	}
	return dhcpCache.Write(dhcpConfig)
}

func DeleteDHCPInterfaceCache(c anchoredCacheCreator, pid, ifaceName string) error {
	dhcpCache, err := newWritableDHCPInterfaceCache(c, pid).IfaceEntry(ifaceName)
	if err != nil {
		return err
	}
	return dhcpCache.Delete()
}

// newReadonlyDHCPInterfaceCache backs the cache with the plain, symlink-following
// filesystem. The only reader is virt-launcher reading its own cache locally
// (pid "self"), not a privileged process crossing into a root it does not
// control, so no-follow resolution would buy nothing here.
func newReadonlyDHCPInterfaceCache(creator cacheCreator, pid string) DHCPInterfaceCache {
	return DHCPInterfaceCache{creator.New(filepath.Join(dhcpInterfaceCacheRoot(pid), virtPrivateDir))}
}

// newWritableDHCPInterfaceCache backs the cache with the symlink-safe filesystem
// anchored at the launcher container root. The writer and remover run in privileged
// virt-handler against a root they do not control, so resolution must not follow
// symlinks.
func newWritableDHCPInterfaceCache(creator anchoredCacheCreator, pid string) DHCPInterfaceCache {
	return DHCPInterfaceCache{creator.NewAnchored(dhcpInterfaceCacheRoot(pid), virtPrivateDir)}
}

func (d DHCPInterfaceCache) IfaceEntry(ifaceName string) (DHCPInterfaceCache, error) {
	const dhcpConfigCacheFileFormat = "vif-cache-%s.json"
	cacheFileName := fmt.Sprintf(dhcpConfigCacheFileFormat, ifaceName)
	cache, err := d.cache.Entry(cacheFileName)
	if err != nil {
		return DHCPInterfaceCache{}, err
	}

	return DHCPInterfaceCache{&cache}, nil
}

func (d DHCPInterfaceCache) Read() (*DHCPConfig, error) {
	cachedIface := &DHCPConfig{}
	_, err := d.cache.Read(cachedIface)
	return cachedIface, err
}

func (d DHCPInterfaceCache) Write(dhcpConfig *DHCPConfig) error {
	return d.cache.Write(dhcpConfig)
}

func (d DHCPInterfaceCache) Delete() error {
	return d.cache.Delete()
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
