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
package eventsclient

import (
	"context"
	"fmt"
	"time"

	grpcstatus "google.golang.org/grpc/status"

	k8sv1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/watch"

	"kubevirt.io/client-go/log"

	"kubevirt.io/kubevirt/pkg/apimachinery/wait"
)

var _ notifierClient = &client{}

type Invoke[T any] struct {
	Event   T
	ErrorCh chan error
}

func NewBufferClient() *client {
	return newBufferClientWithCustomTimeouts(defaultIntervalTimeout, defaultSendTimeout, defaultTotalTimeout)
}

func newBufferClientWithCustomTimeouts(interval, send, total time.Duration) *client {
	return &client{
		domainNotification: make(chan Invoke[*watch.Event]),
		k8sNotification:    make(chan Invoke[*k8sv1.Event]),
		intervalTimeout:    interval,
		sendTimeout:        send,
		totalTimeout:       total,
	}
}

type client struct {
	domainNotification chan Invoke[*watch.Event]
	k8sNotification    chan Invoke[*k8sv1.Event]

	intervalTimeout time.Duration
	sendTimeout     time.Duration
	totalTimeout    time.Duration
}

func (client *client) Close() {
}

func (client *client) HandleDomainEvent(event *watch.Event) error {
	if err := deliver(client, client.domainNotification, event); err != nil {
		if st, ok := grpcstatus.FromError(err); ok {
			return fmt.Errorf("failed to send domain notify event with %s: %w", st.Code(), err)
		}
		return err
	}
	return nil
}

func (client *client) HandleK8SEvent(event *k8sv1.Event) error {
	if err := deliver(client, client.k8sNotification, event); err != nil {
		if st, ok := grpcstatus.FromError(err); ok {
			return fmt.Errorf("failed to notify k8s event with %s: %w", st.Code(), err)
		}
		return err
	}
	return nil
}

// deliver mirrors the semantics of the gRPC notify client.
func deliver[T any](client *client, events chan<- Invoke[T], event T) error {
	return wait.PollImmediately(client.intervalTimeout, client.totalTimeout, func(ctx context.Context) (bool, error) {
		sendCtx, cancel := context.WithTimeout(ctx, client.sendTimeout)
		defer cancel()

		errorCh := make(chan error, 1)
		select {
		case events <- Invoke[T]{Event: event, ErrorCh: errorCh}:
		case <-ctx.Done():
			log.Log.Error("No consumer took the notify event, giving up")
			return false, ctx.Err()
		case <-sendCtx.Done():
			log.Log.Reason(sendCtx.Err()).Warning("No consumer took the notify event")
			return false, nil
		}

		select {
		case err := <-errorCh:
			if err == nil {
				return true, nil
			}
			if isTransientError(err) {
				log.Log.Reason(err).Warning("Failed to deliver notify event, transient error, retrying")
				return false, nil
			}
			log.Log.Reason(err).Error("Failed to deliver notify event")
			return false, err
		case <-sendCtx.Done():
			log.Log.Warning("Timed out waiting for notify event delivery, retrying")
			return false, nil
		case <-ctx.Done():
			log.Log.Error("Timed out waiting for notify event delivery, giving up")
			return false, ctx.Err()
		}
	})
}

func (client *client) DomainEventChan() <-chan Invoke[*watch.Event] {
	return client.domainNotification
}

func (client *client) K8SEventChan() <-chan Invoke[*k8sv1.Event] {
	return client.k8sNotification
}
