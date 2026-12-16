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

package common

import "strings"

const metadataSyncWildcard = "*"

// SyncMetadataKeys makes the entries of dst whose keys match one of patterns
// equal to the corresponding entries of src: a matching key present in src is
// copied to dst, a matching key absent from src is removed from dst. Keys that
// match no pattern are left untouched. dst must not be nil. It reports whether
// dst was modified.
//
// A pattern is either an exact key ("vendor.io/key") or a prefix wildcard
// ("vendor.io/*"). Empty patterns, the bare "*" and wildcards that are not
// trailing are ignored, so that a misconfiguration never turns into a sync-all
// that would strip from dst the keys other components own.
func SyncMetadataKeys(patterns []string, src, dst map[string]string) bool {
	changed := false
	for _, pattern := range patterns {
		prefix, suffix, isGlob := strings.Cut(pattern, metadataSyncWildcard)
		switch {
		case pattern == "", pattern == metadataSyncWildcard, isGlob && suffix != "":
			continue
		case isGlob:
			changed = syncMatchingKeys(prefix, src, dst) || changed
		default:
			changed = syncKey(pattern, src, dst) || changed
		}
	}
	return changed
}

func syncKey(key string, src, dst map[string]string) bool {
	srcVal, srcExists := src[key]
	dstVal, dstExists := dst[key]
	if srcExists == dstExists && srcVal == dstVal {
		return false
	}
	if srcExists {
		dst[key] = srcVal
	} else {
		delete(dst, key)
	}
	return true
}

func syncMatchingKeys(prefix string, src, dst map[string]string) bool {
	changed := false
	for key := range src {
		if strings.HasPrefix(key, prefix) {
			changed = syncKey(key, src, dst) || changed
		}
	}
	for key := range dst {
		if _, inSrc := src[key]; !inSrc && strings.HasPrefix(key, prefix) {
			delete(dst, key)
			changed = true
		}
	}
	return changed
}
