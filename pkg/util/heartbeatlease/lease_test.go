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

package heartbeatlease

import (
	"strings"
	"testing"
)

func TestName(t *testing.T) {
	if got := Name("worker-1"); got != "kubevirt-heartbeat-worker-1" {
		t.Fatalf("Name() = %q", got)
	}

	long := strings.Repeat("n", maxNameLength)
	got := Name(long)
	if len(got) > maxNameLength {
		t.Fatalf("hashed name length = %d", len(got))
	}
	if !strings.HasPrefix(got, NamePrefix) {
		t.Fatalf("hashed name %q does not start with %s", got, NamePrefix)
	}
	if got == NamePrefix+long {
		t.Fatal("a too-long node name was not hashed")
	}
	if Name(long) != got {
		t.Fatal("hashed name is not stable")
	}
}
