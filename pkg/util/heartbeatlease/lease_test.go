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
	if !Fits("worker-1") {
		t.Fatal("worker-1 should fit")
	}
	if Fits("") {
		t.Fatal("an empty node name should not fit")
	}

	borderline := strings.Repeat("n", MaxNameLength-len(NamePrefix))
	if !Fits(borderline) || len(Name(borderline)) != MaxNameLength {
		t.Fatalf("a %d character name should fit", MaxNameLength)
	}
	long := borderline + "n"
	if got := Name(long); got != NamePrefix+long {
		t.Fatalf("Name() changed a long node name: %q", got)
	}
	if Fits(long) {
		t.Fatal("a name longer than 253 characters should not fit")
	}
}

func TestLongNamePrefixDoesNotMatchCanonicalNames(t *testing.T) {
	if strings.HasPrefix(NamePrefix, LongNamePrefix) || strings.HasPrefix(LongNamePrefix, NamePrefix) {
		t.Fatalf("prefixes overlap: %q and %q", NamePrefix, LongNamePrefix)
	}
	// A 64 character node name produces an 83 character Lease name. The old
	// hashed form was also 83 characters, so a length check could not tell
	// them apart. The overflow prefix must not match this name.
	canonical := Name(strings.Repeat("a", 64))
	if len(canonical) != len(NamePrefix)+64 {
		t.Fatalf("length = %d", len(canonical))
	}
	if strings.HasPrefix(canonical, LongNamePrefix) {
		t.Fatalf("%q starts with the overflow prefix", canonical)
	}
	if !IsHeartbeatName(canonical) || !IsHeartbeatName(LongNamePrefix+"abc") {
		t.Fatal("both heartbeat forms should match")
	}
	if IsHeartbeatName(SuppressionLeaseName) || IsHeartbeatName("kubevirt-hb") {
		t.Fatal("suppression lease and a prefix without the dash should not match")
	}
}
