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

package main

import (
	"bytes"
	"os"
	"strings"
	"testing"
)

// kubecli.init registers every Kubernetes API group through scheme.init.
// Linking either into virt-launcher is what inflated the process RSS.
func TestVirtLauncherDoesNotLinkKubecli(t *testing.T) {
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(bin)
	if err != nil {
		t.Fatal(err)
	}

	// Join at runtime. A string constant would land in this test's own rodata
	// and the search would find it even when virt-launcher does not link the package.
	kubecliInit := strings.Join([]string{"kubevirt.io/client-go", "kubecli.init"}, "/")
	schemeInit := strings.Join([]string{"k8s.io/client-go/kubernetes", "scheme.init"}, "/")
	launcherInit := strings.Join([]string{"kubevirt.io/kubevirt/cmd", "virt-launcher.init"}, "/")
	if !bytes.Contains(data, []byte(launcherInit)) {
		t.Fatalf("test binary %s does not contain the virt-launcher init symbol", bin)
	}
	if bytes.Contains(data, []byte(kubecliInit)) {
		t.Fatal("virt-launcher links kubevirt.io/client-go/kubecli")
	}
	if bytes.Contains(data, []byte(schemeInit)) {
		t.Fatal("virt-launcher links k8s.io/client-go/kubernetes/scheme")
	}
}
