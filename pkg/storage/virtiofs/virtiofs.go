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

package virtiofs

import (
	"fmt"
	"path/filepath"

	"kubevirt.io/kubevirt/pkg/util"
)

const ContainerNamePrefix = "virtiofs-"

// This is empty dir
var VirtioFSContainers = "virtiofs-containers"
var VirtioFSContainersMountBaseDir = filepath.Join(util.VirtShareDir, VirtioFSContainers)

// ContainerName returns the virtiofs sidecar name for a volume.
func ContainerName(volumeName string) string {
	return ContainerNamePrefix + volumeName
}

func VirtioFSSocketPath(volumeName string) string {
	socketName := fmt.Sprintf("%s.sock", volumeName)
	return filepath.Join(VirtioFSContainersMountBaseDir, socketName)
}

// VirtiofsdCommand allows only one daemon per volume for the lifetime of the pod.
// QEMU cannot reconnect after virtiofsd exits. Claim the socket in the shared
// emptyDir before exec so kubelet retries fail even if the socket was removed.
func VirtiofsdCommand(socketPath string) []string {
	return []string{
		"/bin/sh", "-ec", `mkdir "$1.started"; shift; exec "$@"`,
		"virtiofsd", socketPath, "/usr/libexec/virtiofsd",
	}
}
