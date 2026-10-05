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

	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/clock"

	v1 "kubevirt.io/api/core/v1"
	"kubevirt.io/client-go/log"

	"kubevirt.io/kubevirt/pkg/safepath"
	cmdclient "kubevirt.io/kubevirt/pkg/virt-handler/cmd-client"
	"kubevirt.io/kubevirt/pkg/virt-handler/isolation"
	notifyclient "kubevirt.io/kubevirt/pkg/virt-handler/notify-client"
	"kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap/api"
)

const eventsStreamBackoffReset = time.Minute

var notImplemented = errors.New("not implemented")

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

	go func() {
		<-ctx.Done()
		client.Close()
	}()

	pingCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()

	err = client.Ping(pingCtx)
	if err != nil {
		if cmdclient.IsUnimplemented(err) {
			return notImplemented
		}
		return err
	}

	go consumeEventsStream(ctx, func(ctx context.Context) {
		stream, err := client.DomainEvents(ctx)
		if err != nil {
			log.Log.Object(vmi).Reason(err).Warning("Failed to open domain events stream")
			return
		}
		processDomainEvents(stream, m.directChan)
		log.Log.Object(vmi).Warning("Domain events stream processing exitted, restart")
	})

	go consumeEventsStream(ctx, func(ctx context.Context) {
		stream, err := client.KubernetesEvents(ctx)
		if err != nil {
			log.Log.Object(vmi).Reason(err).Warning("Failed to open kubernetes events stream")
			return
		}
		processKubernetesEvents(stream, m.recorder, vmi)
		log.Log.Object(vmi).Warning("Domain kubernetes stream processing exitted, restart")
	})

	return nil
}

// consumeEventsStream calls consume, which opens an events stream and processes it until it ends,
// over and over until ctx is done. Reopening a stream which failed or ended is backed off, the
// delay returns to its initial value once eventsStreamBackoffReset passed since it was last
// reset, so a stream which was healthy for a while is reopened quickly.
func consumeEventsStream(ctx context.Context, consume func(ctx context.Context)) {
	backoff := wait.Backoff{
		Duration: 100 * time.Millisecond,
		Factor:   2,
		Jitter:   0.1,
		Steps:    10,
		Cap:      10 * time.Second,
	}.DelayWithReset(clock.RealClock{}, eventsStreamBackoffReset)

	_ = backoff.Until(ctx, true, true, func(ctx context.Context) (bool, error) {
		// Release the stream once consume returns
		streamCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		consume(streamCtx)
		return false, nil
	})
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
		return err
	}
	log.Log.Object(domain).V(3).Infof("Received Domain Event of type %s", response.EventType)
	switch response.EventType {
	case string(watch.Added):
		directChan <- watch.Event{Type: watch.Added, Object: domain}
	case string(watch.Modified):
		directChan <- watch.Event{Type: watch.Modified, Object: domain}
	case string(watch.Deleted):
		directChan <- watch.Event{Type: watch.Deleted, Object: domain}
	default:
		log.Log.Object(domain).Errorf("Domain error event, type %s", response.EventType)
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
