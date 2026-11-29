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
	"context"
	"testing"

	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	v1 "kubevirt.io/api/core/v1"
	"kubevirt.io/client-go/log"

	"kubevirt.io/kubevirt/pkg/util/heartbeatlease"
)

func TestSIGTERMMarksTheNodeUnschedulableWithoutTouchingTheLease(t *testing.T) {
	const (
		nodeName     = "mynode"
		namespace    = "kubevirt"
		oldHeartbeat = "2020-01-01T00:00:00Z"
	)
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: nodeName,
			Labels: map[string]string{
				v1.NodeSchedulable: "true",
			},
			Annotations: map[string]string{
				v1.VirtHandlerHeartbeat: oldHeartbeat,
			},
		},
	}
	lease := &coordinationv1.Lease{
		ObjectMeta: metav1.ObjectMeta{
			Name:      heartbeatlease.Name(nodeName),
			Namespace: namespace,
		},
	}
	client := fake.NewSimpleClientset(node, lease)
	app := &virtHandlerApp{
		HostOverride: nodeName,
		k8sClient:    client,
	}

	app.markNodeAsUnschedulable(log.Log)

	got, err := client.CoreV1().Nodes().Get(context.Background(), nodeName, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if got.Labels[v1.NodeSchedulable] != "false" {
		t.Fatalf("schedulable label = %q, want false", got.Labels[v1.NodeSchedulable])
	}
	if got.Annotations[v1.VirtHandlerHeartbeat] != oldHeartbeat {
		t.Fatalf("heartbeat annotation = %q, want it left at %q", got.Annotations[v1.VirtHandlerHeartbeat], oldHeartbeat)
	}
	if _, err := client.CoordinationV1().Leases(namespace).Get(context.Background(), lease.Name, metav1.GetOptions{}); err != nil {
		t.Fatalf("heartbeat lease was not left in place: %v", err)
	}
}
