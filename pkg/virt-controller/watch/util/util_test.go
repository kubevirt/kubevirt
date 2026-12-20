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

package util_test

import (
	"errors"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"go.uber.org/mock/gomock"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/workqueue"

	virtv1 "kubevirt.io/api/core/v1"
	cdifake "kubevirt.io/client-go/containerizeddataimporter/fake"
	"kubevirt.io/client-go/kubecli"
	cdiv1 "kubevirt.io/containerized-data-importer-api/pkg/apis/core/v1beta1"

	watchutil "kubevirt.io/kubevirt/pkg/virt-controller/watch/util"
)

type fakeRateLimitingQueue struct {
	workqueue.TypedRateLimitingInterface[string]
	item              string
	shutdown          bool
	doneCount         int
	forgetCount       int
	addRateLimitCount int
	addAfterKey       string
	addAfterDuration  time.Duration
	addAfterCount     int
}

func (q *fakeRateLimitingQueue) Get() (string, bool) {
	return q.item, q.shutdown
}

func (q *fakeRateLimitingQueue) Done(_ string) {
	q.doneCount++
}

func (q *fakeRateLimitingQueue) Forget(_ string) {
	q.forgetCount++
}

func (q *fakeRateLimitingQueue) AddRateLimited(_ string) {
	q.addRateLimitCount++
}

func (q *fakeRateLimitingQueue) AddAfter(item string, duration time.Duration) {
	q.addAfterKey = item
	q.addAfterDuration = duration
	q.addAfterCount++
}

var _ = Describe("Watch Util", func() {
	Context("ProcessWorkItem", func() {
		It("should return false without calling handler when queue is shut down", func() {
			queue := &fakeRateLimitingQueue{shutdown: true}
			called := false

			cont := watchutil.ProcessWorkItem(queue, func(_ string) (time.Duration, error) {
				called = true
				return 0, nil
			})

			Expect(cont).To(BeFalse())
			Expect(called).To(BeFalse())
			Expect(queue.doneCount).To(Equal(0))
			Expect(queue.forgetCount).To(Equal(0))
			Expect(queue.addRateLimitCount).To(Equal(0))
			Expect(queue.addAfterCount).To(Equal(0))
		})

		It("should forget and mark done when handler succeeds without requeue", func() {
			queue := &fakeRateLimitingQueue{item: "default/test-vm"}
			var receivedKey string

			cont := watchutil.ProcessWorkItem(queue, func(key string) (time.Duration, error) {
				receivedKey = key
				return 0, nil
			})

			Expect(cont).To(BeTrue())
			Expect(receivedKey).To(Equal("default/test-vm"))
			Expect(queue.doneCount).To(Equal(1))
			Expect(queue.forgetCount).To(Equal(1))
			Expect(queue.addRateLimitCount).To(Equal(0))
			Expect(queue.addAfterCount).To(Equal(0))
		})

		It("should rate-limit requeue when handler returns an error with zero duration", func() {
			queue := &fakeRateLimitingQueue{item: "default/test-vm"}

			cont := watchutil.ProcessWorkItem(queue, func(_ string) (time.Duration, error) {
				return 0, errors.New("sync failed")
			})

			Expect(cont).To(BeTrue())
			Expect(queue.doneCount).To(Equal(1))
			Expect(queue.forgetCount).To(Equal(0))
			Expect(queue.addRateLimitCount).To(Equal(1))
			Expect(queue.addAfterCount).To(Equal(0))
		})

		DescribeTable("should call AddAfter when requeueAfter is positive",
			func(requeueAfter time.Duration, handlerErr error) {
				queue := &fakeRateLimitingQueue{item: "default/test-vm"}

				cont := watchutil.ProcessWorkItem(queue, func(_ string) (time.Duration, error) {
					return requeueAfter, handlerErr
				})

				Expect(cont).To(BeTrue())
				Expect(queue.doneCount).To(Equal(1))
				Expect(queue.forgetCount).To(Equal(0))
				Expect(queue.addRateLimitCount).To(Equal(0))
				Expect(queue.addAfterCount).To(Equal(1))
				Expect(queue.addAfterKey).To(Equal("default/test-vm"))
				Expect(queue.addAfterDuration).To(Equal(requeueAfter))
			},
			Entry("without error", 5*time.Second, nil),
			Entry("with error taking precedence over rate limiting", 5*time.Second, errors.New("retry later")),
		)
	})

	Context("PodsUsingPVCs", func() {
		newPodInformer := func(indexers cache.Indexers) cache.SharedIndexInformer {
			return cache.NewSharedIndexInformer(&cache.ListWatch{}, &corev1.Pod{}, 0, indexers)
		}

		DescribeTable("should return empty slice immediately when pvcNames is empty",
			func(pvcNames sets.String) {
				pods, err := watchutil.PodsUsingPVCs(nil, "default", pvcNames)
				Expect(err).NotTo(HaveOccurred())
				Expect(pods).To(BeEmpty())
			},
			Entry("empty set", sets.NewString()),
			Entry("nil set", sets.String(nil)),
		)

		It("should return an error when the namespace index is missing", func() {
			informer := newPodInformer(cache.Indexers{})

			pods, err := watchutil.PodsUsingPVCs(informer, "default", sets.NewString("target-pvc"))

			Expect(err).To(HaveOccurred())
			Expect(pods).To(BeNil())
		})

		It("should return an error when the indexer contains a non-Pod object", func() {
			informer := newPodInformer(cache.Indexers{
				cache.NamespaceIndex: cache.MetaNamespaceIndexFunc,
			})
			cm := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{Name: "not-a-pod", Namespace: "default"},
			}
			Expect(informer.GetIndexer().Add(cm)).To(Succeed())

			pods, err := watchutil.PodsUsingPVCs(informer, "default", sets.NewString("target-pvc"))

			Expect(err).To(MatchError(ContainSubstring("expected Pod, got *v1.ConfigMap")))
			Expect(pods).To(BeNil())
		})

		It("should return only non-succeeded pods in the target namespace referencing listed PVCs", func() {
			informer := newPodInformer(cache.Indexers{
				cache.NamespaceIndex: cache.MetaNamespaceIndexFunc,
			})

			podWithPVC := func(name, namespace string, phase corev1.PodPhase, claimName string) *corev1.Pod {
				return &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
					Status:     corev1.PodStatus{Phase: phase},
					Spec: corev1.PodSpec{
						Volumes: []corev1.Volume{
							{
								Name: "disk",
								VolumeSource: corev1.VolumeSource{
									PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
										ClaimName: claimName,
									},
								},
							},
						},
					},
				}
			}

			nonPVCPod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "empty-dir-pod", Namespace: "default"},
				Status:     corev1.PodStatus{Phase: corev1.PodRunning},
				Spec: corev1.PodSpec{
					Volumes: []corev1.Volume{
						{
							Name:         "tmp",
							VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}},
						},
					},
				},
			}

			for _, obj := range []interface{}{
				podWithPVC("matching-pod", "default", corev1.PodRunning, "target-pvc"),
				podWithPVC("succeeded-pod", "default", corev1.PodSucceeded, "target-pvc"),
				podWithPVC("other-ns-pod", "other", corev1.PodRunning, "target-pvc"),
				podWithPVC("other-pvc-pod", "default", corev1.PodRunning, "other-pvc"),
				nonPVCPod,
			} {
				Expect(informer.GetIndexer().Add(obj)).To(Succeed())
			}

			pods, err := watchutil.PodsUsingPVCs(informer, "default", sets.NewString("target-pvc"))

			Expect(err).NotTo(HaveOccurred())
			Expect(pods).To(HaveLen(1))
			Expect(pods[0].Name).To(Equal("matching-pod"))
		})
	})

	Context("CreateDataVolumeManifest", func() {
		newVM := func(priorityClassName string) *virtv1.VirtualMachine {
			return &virtv1.VirtualMachine{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-vm",
					Namespace: "default",
					UID:       "test-vm-uid",
				},
				Spec: virtv1.VirtualMachineSpec{
					Template: &virtv1.VirtualMachineInstanceTemplateSpec{
						Spec: virtv1.VirtualMachineInstanceSpec{
							PriorityClassName: priorityClassName,
						},
					},
				},
			}
		}

		DescribeTable("should set labels, annotations, owner reference, and priority class",
			func(templateLabels, templateAnnotations map[string]string, dvPriority, vmPriority, expectedPriority string) {
				vm := newVM(vmPriority)
				template := virtv1.DataVolumeTemplateSpec{
					ObjectMeta: metav1.ObjectMeta{
						Name:        "test-dv",
						Labels:      templateLabels,
						Annotations: templateAnnotations,
					},
					Spec: cdiv1.DataVolumeSpec{
						Source: &cdiv1.DataVolumeSource{
							Blank: &cdiv1.DataVolumeBlankImage{},
						},
						PriorityClassName: dvPriority,
					},
				}

				dv, err := watchutil.CreateDataVolumeManifest(nil, template, vm)

				Expect(err).NotTo(HaveOccurred())
				Expect(dv.Name).To(Equal("test-dv"))
				Expect(dv.Spec.PriorityClassName).To(Equal(expectedPriority))
				Expect(dv.Labels).To(HaveKeyWithValue(virtv1.CreatedByLabel, string(vm.UID)))
				for k, v := range templateLabels {
					Expect(dv.Labels).To(HaveKeyWithValue(k, v))
				}
				for k, v := range templateAnnotations {
					Expect(dv.Annotations).To(HaveKeyWithValue(k, v))
				}
				Expect(dv.OwnerReferences).To(Equal([]metav1.OwnerReference{
					*metav1.NewControllerRef(vm, virtv1.VirtualMachineGroupVersionKind),
				}))
			},
			Entry("inherits VM priority class and preserves template metadata",
				map[string]string{"app": "demo"},
				map[string]string{"custom": "val"},
				"", "vm-priority", "vm-priority",
			),
			Entry("keeps explicit template priority class and handles nil labels",
				nil,
				nil,
				"dv-priority", "vm-priority", "dv-priority",
			),
		)

		It("should return an error when resolving the clone source fails", func() {
			ctrl := gomock.NewController(GinkgoT())
			virtClient := kubecli.NewMockKubevirtClient(ctrl)
			cdiClient := cdifake.NewSimpleClientset()
			virtClient.EXPECT().CdiClient().Return(cdiClient).AnyTimes()

			vm := newVM("vm-priority")
			template := virtv1.DataVolumeTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Name: "test-dv"},
				Spec: cdiv1.DataVolumeSpec{
					SourceRef: &cdiv1.DataVolumeSourceRef{
						Kind: "DataSource",
						Name: "missing-ds",
					},
				},
			}

			dv, err := watchutil.CreateDataVolumeManifest(virtClient, template, vm)

			Expect(err).To(MatchError(ContainSubstring("not found")))
			Expect(dv).To(BeNil())
		})
	})
})
