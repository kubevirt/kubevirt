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

const (
	HypervFeatureBase            = "base"
	HypervFeatureTime            = "time"
	HypervFeatureVPIndex         = "vpindex"
	HypervFeatureTLBFlush        = "tlbflush"
	HypervFeatureIPI             = "ipi"
	HypervFeatureSynIC           = "synic"
	HypervFeatureSynIC2          = "synic2"
	HypervFeatureFrequencies     = "frequencies"
	HypervFeatureReset           = "reset"
	HypervFeatureRuntime         = "runtime"
	HypervFeatureSynICTimer      = "synictimer"
	HypervFeatureReenlightenment = "reenlightenment"
)

// AllHypervFeatures returns the known Hyper-V enlightenment label suffixes.
func AllHypervFeatures() []string {
	return []string{
		HypervFeatureBase,
		HypervFeatureTime,
		HypervFeatureVPIndex,
		HypervFeatureTLBFlush,
		HypervFeatureIPI,
		HypervFeatureSynIC,
		HypervFeatureSynIC2,
		HypervFeatureFrequencies,
		HypervFeatureReset,
		HypervFeatureRuntime,
		HypervFeatureSynICTimer,
		HypervFeatureReenlightenment,
	}
}
