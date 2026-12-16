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

package virtcontroller

import (
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	snapshotv1 "kubevirt.io/api/snapshot/v1beta1"

	"kubevirt.io/kubevirt/pkg/pointer"
)

var _ = Describe("VMSnapshot Collector", func() {
	fixedTime := metav1.NewTime(time.Now())

	newSnapshot := func(name, namespace, vmName string, status *snapshotv1.VirtualMachineSnapshotStatus) *snapshotv1.VirtualMachineSnapshot {
		return &snapshotv1.VirtualMachineSnapshot{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: namespace,
			},
			Spec: snapshotv1.VirtualMachineSnapshotSpec{
				Source: corev1.TypedLocalObjectReference{
					APIGroup: pointer.P("kubevirt.io"),
					Kind:     "VirtualMachine",
					Name:     vmName,
				},
			},
			Status: status,
		}
	}

	succeededStatus := func() *snapshotv1.VirtualMachineSnapshotStatus {
		return &snapshotv1.VirtualMachineSnapshotStatus{
			CreationTime: &fixedTime,
			ReadyToUse:   pointer.P(true),
			Phase:        snapshotv1.Succeeded,
		}
	}

	It("should report no results when there are no snapshots", func() {
		Expect(reportVMSnapshotStats(nil)).To(BeEmpty())
	})

	It("should report the creation timestamp of a succeeded snapshot", func() {
		snapshots := []*snapshotv1.VirtualMachineSnapshot{
			newSnapshot("snapshot-name", "namespace", "vm-name", succeededStatus()),
		}

		cr := reportVMSnapshotStats(snapshots)

		Expect(cr).To(HaveLen(1))
		Expect(cr[0].Metric.GetOpts().Name).To(Equal("kubevirt_vmsnapshot_succeeded_timestamp_seconds"))
		Expect(cr[0].Labels).To(Equal([]string{"vm-name", "snapshot-name", "namespace"}))
		Expect(cr[0].Value).To(Equal(float64(fixedTime.Unix())))
	})

	It("should not report a snapshot that is no longer in the store", func() {
		// A previously reported snapshot that has since been deleted must not
		// linger: the collector rebuilds results from the store on every scrape.
		snapshots := []*snapshotv1.VirtualMachineSnapshot{
			newSnapshot("snapshot-name", "namespace", "vm-name", succeededStatus()),
		}
		Expect(reportVMSnapshotStats(snapshots)).To(HaveLen(1))

		Expect(reportVMSnapshotStats(nil)).To(BeEmpty())
	})

	DescribeTable("should not report snapshots that have not succeeded",
		func(phase snapshotv1.VirtualMachineSnapshotPhase) {
			snapshots := []*snapshotv1.VirtualMachineSnapshot{
				newSnapshot("snapshot-name", "namespace", "vm-name", &snapshotv1.VirtualMachineSnapshotStatus{
					CreationTime: &fixedTime,
					Phase:        phase,
				}),
			}

			Expect(reportVMSnapshotStats(snapshots)).To(BeEmpty())
		},
		Entry("in progress", snapshotv1.InProgress),
		Entry("failed", snapshotv1.Failed),
		Entry("deleting", snapshotv1.Deleting),
		Entry("unknown", snapshotv1.PhaseUnset),
	)

	It("should skip snapshots with no status without panicking", func() {
		snapshots := []*snapshotv1.VirtualMachineSnapshot{
			newSnapshot("snapshot-name", "namespace", "vm-name", nil),
		}

		Expect(reportVMSnapshotStats(snapshots)).To(BeEmpty())
	})

	It("should skip succeeded snapshots with no creation time without panicking", func() {
		snapshots := []*snapshotv1.VirtualMachineSnapshot{
			newSnapshot("snapshot-name", "namespace", "vm-name", &snapshotv1.VirtualMachineSnapshotStatus{
				Phase: snapshotv1.Succeeded,
			}),
		}

		Expect(reportVMSnapshotStats(snapshots)).To(BeEmpty())
	})

	It("should report each succeeded snapshot independently", func() {
		snapshots := []*snapshotv1.VirtualMachineSnapshot{
			newSnapshot("snapshot-1", "namespace", "vm-name", succeededStatus()),
			newSnapshot("snapshot-2", "other-namespace", "other-vm", succeededStatus()),
			newSnapshot("snapshot-3", "namespace", "vm-name", &snapshotv1.VirtualMachineSnapshotStatus{
				Phase: snapshotv1.InProgress,
			}),
		}

		cr := reportVMSnapshotStats(snapshots)

		Expect(cr).To(HaveLen(2))
		Expect(cr[0].Labels).To(Equal([]string{"vm-name", "snapshot-1", "namespace"}))
		Expect(cr[1].Labels).To(Equal([]string{"other-vm", "snapshot-2", "other-namespace"}))
	})
})
