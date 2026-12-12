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
package notifymanager

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/tools/record"

	v1 "kubevirt.io/api/core/v1"
	"kubevirt.io/client-go/log"

	"kubevirt.io/kubevirt/pkg/safepath"
	cmdclient "kubevirt.io/kubevirt/pkg/virt-handler/cmd-client"
	"kubevirt.io/kubevirt/pkg/virt-handler/isolation"
	notifyclient "kubevirt.io/kubevirt/pkg/virt-handler/notify-client"
	"kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap/api"
)

var notImplemented error = errors.New("Not implemented")

func NewNotifyV2Manager(directChan chan<- watch.Event,
	recorder record.EventRecorder, podIsolationDetector isolation.PodIsolationDetector) *notifyV2Manager {
	return &notifyV2Manager{
		directChan:           directChan,
		recorder:             recorder,
		podIsolationDetector: podIsolationDetector,
	}
}

type notifyV2Manager struct {
	podIsolationDetector isolation.PodIsolationDetector
	directChan           chan<- watch.Event
	recorder             record.EventRecorder
}

func (m *notifyV2Manager) StartDomainNotify(domainPipeStopChan <-chan struct{}, vmi *v1.VirtualMachineInstance) error {
	res, err := m.podIsolationDetector.Detect(vmi)
	if err != nil {
		return err
	}

	root, err := res.MountRoot()
	if err != nil {
		return err
	}
	socket, err := safepath.JoinNoFollow(root, cmdclient.SocketOnGuest())
	if err != nil {
		return err
	}

	// TODO when do we re-init?
	var client notifyclient.NotifyClient
	err = socket.ExecuteNoFollow(func(safePath string) error {
		client, err = notifyclient.NewClient(safePath)
		return err
	})
	if err != nil {
		return err
	}

	// 	// TODO need to use one ctx
	ctx := contextFromChan(domainPipeStopChan)

	pingCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()

	err = client.Ping(pingCtx)
	if err != nil {
		if cmdclient.IsUnimplemented(err) {
			return notImplemented
		}
		return err
	}

	go func(directChan chan<- watch.Event) {
		for {
			select {
			case <-ctx.Done():
				return
			default:
			}
			eventsCtx, cancel := context.WithCancel(ctx)
			stream, err := client.DomainEvents(eventsCtx)
			if err != nil {
				cancel()
				continue
			}
			processDomainEvents(stream, directChan)
			cancel()
		}
	}(m.directChan)

	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			default:
			}
			eventsCtx, cancel := context.WithCancel(ctx)
			stream, err := client.KubernetesEvents(eventsCtx)
			if err != nil {
				cancel()
				continue
			}
			processKubernetesEvents(stream, m.recorder, vmi)
			cancel()
		}
	}()

	return nil
}

func processDomainEvents(stream notifyclient.DomainEventsStream, directChan chan<- watch.Event) {
	for {
		err := processDomainEvent(stream, directChan)
		if err != nil {
			log.Log.Reason(err).Info("Stopped processing domain events")
			return
		}
	}
}

func processDomainEvent(stream notifyclient.DomainEventsStream, directChan chan<- watch.Event) error {
	response, err := stream.Recv()
	if err != nil {
		return err
	}

	domain := &api.Domain{}
	err = json.Unmarshal(response.Domain, domain)
	if err != nil {
		log.Log.Errorf("Failed to unmarshal domain json object")
		// TODO beh
	}
	log.Log.Object(domain).V(3).Infof("Received Domain Event of type %s", response.EventType)
	switch response.EventType {
	case string(watch.Added):
		directChan <- watch.Event{Type: watch.Added, Object: domain}
	case string(watch.Modified):
		directChan <- watch.Event{Type: watch.Modified, Object: domain}
	case string(watch.Deleted):
		directChan <- watch.Event{Type: watch.Deleted, Object: domain}
	case string(watch.Error):
		// log.Log.Object(domain).Errorf("Domain error event with message: %s", status.Message)
	}
	return nil
}

func processKubernetesEvents(stream notifyclient.KubernetesEventsStream, recorder record.EventRecorder, vmi *v1.VirtualMachineInstance) {
	for {
		response, err := stream.Recv()
		if err != nil {
			log.Log.Reason(err).Info("Stopped processing kubernetes events")
			return
		}

		recorder.Event(vmi, response.Type, response.Reason, response.Message)
	}
}
